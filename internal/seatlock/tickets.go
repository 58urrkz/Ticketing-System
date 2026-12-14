package seatlock

import (
	"database/sql"
	"errors"
	"image"
	"image/color"
	_ "image/jpeg"
	"image/png"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/makiuchi-d/gozxing"
	"github.com/makiuchi-d/gozxing/qrcode"
)

type ticketView struct {
	ID          int64      `json:"id"`
	BookingID   int64      `json:"bookingId"`
	Code        string     `json:"code"`
	Status      string     `json:"status"`
	EventName   string     `json:"eventName"`
	Venue       string     `json:"venue"`
	StartsAt    time.Time  `json:"startsAt"`
	Seat        string     `json:"seat"`
	HolderName  *string    `json:"holderName"`
	IssuedAt    time.Time  `json:"issuedAt"`
	CheckedInAt *time.Time `json:"checkedInAt"`
}

const ticketQuery = `SELECT t.id,t.booking_id,t.code,t.status,e.name,e.venue,e.starts_at,
	CONCAT(s.section,' ',s.row_label,s.seat_number),t.holder_name,t.issued_at,t.checked_in_at
	FROM tickets t JOIN events e ON e.id=t.event_id JOIN seats s ON s.id=t.seat_id`

func scanTicketRecord(row scanner) (ticketView, error) {
	var t ticketView
	err := row.Scan(&t.ID, &t.BookingID, &t.Code, &t.Status, &t.EventName, &t.Venue, &t.StartsAt, &t.Seat, &t.HolderName, &t.IssuedAt, &t.CheckedInAt)
	return t, err
}

func (a *App) tickets(c *gin.Context) {
	rows, err := a.db.QueryContext(c.Request.Context(), ticketQuery+" WHERE t.user_id=? ORDER BY t.issued_at DESC,t.id DESC", caller(c).ID)
	if err != nil {
		respondError(c, err)
		return
	}
	defer rows.Close()
	items := make([]ticketView, 0)
	for rows.Next() {
		t, err := scanTicketRecord(rows)
		if err != nil {
			respondError(c, err)
			return
		}
		items = append(items, t)
	}
	if err := rows.Err(); err != nil {
		respondError(c, err)
		return
	}
	c.JSON(200, items)
}

func (a *App) ticketPNG(c *gin.Context) {
	id, ok := positiveID(c, "ticketId")
	if !ok {
		return
	}
	var code string
	err := a.db.QueryRowContext(c.Request.Context(), "SELECT code FROM tickets WHERE id=? AND user_id=?", id, caller(c).ID).Scan(&code)
	if err != nil {
		respondError(c, err)
		return
	}
	matrix, err := qrcode.NewQRCodeWriter().Encode("SEATLOCK-"+code, gozxing.BarcodeFormat_QR_CODE, 360, 360, nil)
	if err != nil {
		respondError(c, err)
		return
	}
	img := image.NewGray(image.Rect(0, 0, matrix.GetWidth(), matrix.GetHeight()))
	for y := 0; y < matrix.GetHeight(); y++ {
		for x := 0; x < matrix.GetWidth(); x++ {
			if !matrix.Get(x, y) {
				img.SetGray(x, y, color.Gray{Y: 255})
			}
		}
	}
	c.Header("Content-Type", "image/png")
	c.Header("Cache-Control", "private, no-store")
	_ = png.Encode(c.Writer, img)
}

func (a *App) checkIn(c *gin.Context) {
	var req struct {
		Code string `json:"code"`
	}
	if !parseBody(c, &req) {
		return
	}
	a.admitTicket(c, req.Code)
}

func (a *App) scanTicket(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 12<<20)
	if err := c.Request.ParseMultipartForm(12 << 20); err != nil {
		problem(c, 400, "Upload a JPG or PNG image up to 12 MB")
		return
	}
	defer c.Request.MultipartForm.RemoveAll()
	file, _, err := c.Request.FormFile("image")
	if err != nil {
		problem(c, 400, "An image is required")
		return
	}
	defer file.Close()
	cfg, _, err := image.DecodeConfig(file)
	if err != nil || cfg.Width < 1 || cfg.Height < 1 || uint64(cfg.Width)*uint64(cfg.Height) > 25_000_000 {
		problem(c, 400, "That file isn't an image we can read (use JPG or PNG)")
		return
	}
	if _, err := file.Seek(0, 0); err != nil {
		respondError(c, err)
		return
	}
	img, _, err := image.Decode(file)
	if err != nil {
		problem(c, 400, "That file isn't an image we can read (use JPG or PNG)")
		return
	}
	bitmap, err := gozxing.NewBinaryBitmapFromImage(img)
	if err != nil {
		problem(c, 400, "That file isn't an image we can read")
		return
	}
	result, err := qrcode.NewQRCodeReader().Decode(bitmap, map[gozxing.DecodeHintType]any{gozxing.DecodeHintType_TRY_HARDER: true})
	if err != nil {
		problem(c, 400, "No QR code found in the photo. Hold the ticket flat and closer, then try again")
		return
	}
	a.admitTicket(c, result.GetText())
}

func (a *App) admitTicket(c *gin.Context, value string) {
	code := strings.TrimPrefix(strings.ToUpper(strings.Join(strings.Fields(value), "")), "SEATLOCK-")
	if code == "" {
		c.JSON(200, gin.H{"result": "INVALID", "message": "No ticket code", "ticket": nil, "checkedInAt": nil})
		return
	}
	ctx := c.Request.Context()
	var ticket *ticketView
	state, message := "INVALID", "Ticket code not found"
	err := transact(ctx, a.db, func(tx *sql.Tx) error {
		t, err := scanTicketRecord(tx.QueryRowContext(ctx, ticketQuery+" WHERE t.code=? FOR UPDATE OF t", code))
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		ticket = &t
		if t.Status == "USED" {
			state, message = "ALREADY_USED", "This ticket has already been checked in"
			return nil
		}
		now := time.Now().UTC().Truncate(time.Microsecond)
		staff := caller(c).Name
		if _, err := tx.ExecContext(ctx, "UPDATE tickets SET status='USED',checked_in_at=?,checked_in_by=? WHERE id=?", now, staff, t.ID); err != nil {
			return err
		}
		ticket.Status, ticket.CheckedInAt = "USED", &now
		state, message = "ADMITTED", "Ticket accepted"
		return nil
	})
	if err != nil {
		respondError(c, err)
		return
	}
	var when *time.Time
	if ticket != nil {
		when = ticket.CheckedInAt
	}
	c.JSON(200, gin.H{"result": state, "message": message, "ticket": ticket, "checkedInAt": when})
}
