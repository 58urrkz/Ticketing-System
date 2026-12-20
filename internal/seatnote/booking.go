package seatnote

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/go-sql-driver/mysql"
	"github.com/redis/go-redis/v9"
)

type holdRequest struct {
	EventID int64   `json:"eventId"`
	SeatIDs []int64 `json:"seatIds"`
	Name    string  `json:"name"`
	Email   string  `json:"email"`
}

type seatConflict struct{ ids []int64 }

func (s seatConflict) Error() string { return "One or more seats are no longer available" }

func (s seatConflict) Unwrap() error { return failure{409, s.Error()} }

type bookingView struct {
	ID        int64      `json:"id"`
	EventID   int64      `json:"eventId"`
	UserID    string     `json:"userId"`
	Status    string     `json:"status"`
	Total     int64      `json:"totalCents"`
	ExpiresAt time.Time  `json:"expiresAt"`
	CreatedAt time.Time  `json:"createdAt"`
	Seats     []seatView `json:"seats"`
	Name      *string    `json:"customerName"`
	Email     *string    `json:"customerEmail"`
}

const bookingColumns = "id,event_id,user_id,status,total_cents,expires_at,created_at,customer_name,customer_email"

func scanBooking(row scanner) (bookingView, error) {
	var b bookingView
	err := row.Scan(&b.ID, &b.EventID, &b.UserID, &b.Status, &b.Total, &b.ExpiresAt, &b.CreatedAt, &b.Name, &b.Email)
	return b, err
}

func bookingSeats(ctx context.Context, q queryer, id int64) ([]seatView, error) {
	return readSeats(ctx, q, "SELECT "+seatColumns+" FROM booking_seats bs JOIN seats s ON s.id=bs.seat_id WHERE bs.booking_id=? ORDER BY s.id", id)
}

func (a *App) findBooking(ctx context.Context, q queryer, id int64, user string) (bookingView, error) {
	b, err := scanBooking(q.QueryRowContext(ctx, "SELECT "+bookingColumns+" FROM bookings WHERE id=? AND user_id=?", id, user))
	if err != nil {
		return b, err
	}
	b.Seats, err = bookingSeats(ctx, q, b.ID)
	return b, err
}

func requestHash(value any) string {
	data, _ := json.Marshal(value)
	checksum := sha256.Sum256(data)
	return hex.EncodeToString(checksum[:])
}

func nonempty(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func (a *App) replayHold(ctx context.Context, user, key, hash string) (bookingView, bool, error) {
	if key == "" {
		return bookingView{}, false, nil
	}
	var id int64
	var oldHash string
	err := a.db.QueryRowContext(ctx, "SELECT id,request_hash FROM bookings WHERE user_id=? AND idempotency_key=?", user, key).Scan(&id, &oldHash)
	if errors.Is(err, sql.ErrNoRows) {
		return bookingView{}, false, nil
	}
	if err != nil {
		return bookingView{}, false, err
	}
	if oldHash != hash {
		return bookingView{}, false, failure{422, "Idempotency-Key was already used for a different booking request"}
	}
	b, err := a.findBooking(ctx, a.db, id, user)
	return b, true, err
}

func (a *App) hold(c *gin.Context) {
	var req holdRequest
	if !parseBody(c, &req) {
		return
	}
	if len(req.SeatIDs) == 0 || len(req.SeatIDs) > 10 || req.EventID < 1 {
		problem(c, 400, "Select between 1 and 10 seats for an event")
		return
	}
	slices.Sort(req.SeatIDs)
	if req.SeatIDs[0] < 1 || len(slices.Compact(slices.Clone(req.SeatIDs))) != len(req.SeatIDs) {
		problem(c, 400, "Duplicate or invalid seat IDs")
		return
	}
	key := strings.TrimSpace(c.GetHeader("Idempotency-Key"))
	if len(key) > 100 {
		problem(c, 400, "Idempotency-Key is too long")
		return
	}
	user := caller(c)
	req.Name, req.Email = strings.TrimSpace(req.Name), normalizedEmail(req.Email)
	if utf8.RuneCountInString(req.Name) > 100 || (req.Email != "" && !validEmail(req.Email)) {
		problem(c, 400, "Invalid booking contact")
		return
	}
	if !user.Guest {
		if req.Name == "" {
			req.Name = user.Name
		}
		if req.Email == "" && user.Email != nil {
			req.Email = *user.Email
		}
	}
	ctx := c.Request.Context()
	event, err := a.findEvent(ctx, req.EventID)
	if err != nil {
		respondError(c, err)
		return
	}
	if event.QueueEnabled {
		if err := a.requireAdmission(ctx, req.EventID, user.ID, c.GetHeader("X-Queue-Token")); err != nil {
			respondError(c, err)
			return
		}
	}
	book, replayed, err := a.reserve(ctx, user.ID, key, req)
	if err != nil {
		respondError(c, err)
		return
	}
	if replayed {
		c.Header("Idempotent-Replayed", "true")
		c.JSON(200, book)
		return
	}
	c.Header("Location", fmt.Sprintf("/api/bookings/%d", book.ID))
	c.JSON(201, book)
}

func (a *App) reserve(ctx context.Context, user, key string, req holdRequest) (bookingView, bool, error) {
	hash := requestHash(req)
	if b, replayed, err := a.replayHold(ctx, user, key, hash); replayed || err != nil {
		return b, replayed, err
	}
	if a.config.LockingStrategy == "REDIS" {
		unlock, err := a.acquireRedisSeats(ctx, req.SeatIDs)
		if err != nil {
			if b, replayed, replayErr := a.replayHold(ctx, user, key, hash); replayed || replayErr != nil {
				return b, replayed, replayErr
			}
			return bookingView{}, false, err
		}
		defer unlock()
	}
	var id int64
	err := transact(ctx, a.db, func(tx *sql.Tx) error {
		marks := strings.TrimSuffix(strings.Repeat("?,", len(req.SeatIDs)), ",")
		args := make([]any, len(req.SeatIDs))
		for i, id := range req.SeatIDs {
			args[i] = id
		}
		statement := "SELECT s.id,s.event_id,s.price_cents,s.status,s.version FROM seats s WHERE s.id IN (" + marks + ") ORDER BY s.id"
		if a.config.LockingStrategy == "PESSIMISTIC" {
			statement += " FOR UPDATE"
		}
		rows, err := tx.QueryContext(ctx, statement, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		type reservationSeat struct {
			id, version int64
		}
		seats := make([]reservationSeat, 0, len(req.SeatIDs))
		var taken []int64
		var total int64
		for rows.Next() {
			var seat reservationSeat
			var eventID, price int64
			var status string
			if err := rows.Scan(&seat.id, &eventID, &price, &status, &seat.version); err != nil {
				return err
			}
			if eventID != req.EventID {
				return failure{400, "One or more seats do not belong to this event"}
			}
			if status != "AVAILABLE" {
				taken = append(taken, seat.id)
			}
			total += price
			seats = append(seats, seat)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(seats) != len(req.SeatIDs) {
			return failure{404, "One or more seats do not exist"}
		}
		if len(taken) != 0 {
			return seatConflict{taken}
		}
		now := time.Now().UTC().Truncate(time.Microsecond)
		expires := now.Add(a.config.HoldTTL)
		res, err := tx.ExecContext(ctx, `INSERT INTO bookings(event_id,user_id,status,total_cents,expires_at,
			idempotency_key,request_hash,customer_name,customer_email,created_at,updated_at)
			VALUES(?,?,'HELD',?,?,?,?,?,?,?,?)`, req.EventID, user, total, expires, nonempty(key), hash, nonempty(req.Name), nonempty(req.Email), now, now)
		if err != nil {
			return err
		}
		id, err = res.LastInsertId()
		if err != nil {
			return err
		}
		for _, s := range seats {
			result, err := tx.ExecContext(ctx, "UPDATE seats SET status='HELD',booking_id=?,hold_expires_at=?,version=version+1 WHERE id=? AND status='AVAILABLE' AND version=?", id, expires, s.id, s.version)
			if err != nil {
				return err
			}
			updated, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if updated != 1 {
				return seatConflict{[]int64{s.id}}
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO booking_seats(booking_id,seat_id) VALUES(?,?)", id, s.id); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		if b, replayed, replayErr := a.replayHold(ctx, user, key, hash); replayed || replayErr != nil {
			return b, replayed, replayErr
		}
		var dbErr *mysql.MySQLError
		if errors.As(err, &dbErr) && (dbErr.Number == 1062 || dbErr.Number == 1213 || dbErr.Number == 1205) {
			err = seatConflict{req.SeatIDs}
		}
		return bookingView{}, false, err
	}
	a.seatsChanged(req.EventID)
	b, err := a.findBooking(ctx, a.db, id, user)
	return b, false, err
}

var releaseSeatLock = redis.NewScript(`
	if redis.call('GET', KEYS[1]) == ARGV[1] then
		return redis.call('DEL', KEYS[1])
	end
	return 0
`)

func (a *App) acquireRedisSeats(ctx context.Context, ids []int64) (func(), error) {
	token, err := randomString(16)
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(ids))
	unlock := func() {
		releaseCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		for _, key := range keys {
			_ = releaseSeatLock.Run(releaseCtx, a.redis, []string{key}, token).Err()
		}
	}
	for _, id := range ids {
		key := fmt.Sprintf("seatlock:go:seat-lock:%d", id)
		acquired, err := a.redis.SetNX(ctx, key, token, 5*time.Second).Result()
		if err != nil {
			unlock()
			return nil, err
		}
		if !acquired {
			unlock()
			return nil, seatConflict{[]int64{id}}
		}
		keys = append(keys, key)
	}
	return unlock, nil
}

func (a *App) booking(c *gin.Context) {
	id, ok := positiveID(c, "bookingId")
	if !ok {
		return
	}
	b, err := a.findBooking(c.Request.Context(), a.db, id, caller(c).ID)
	if err != nil {
		respondError(c, err)
		return
	}
	c.JSON(200, b)
}

func (a *App) bookings(c *gin.Context) {
	ctx := c.Request.Context()
	rows, err := a.db.QueryContext(ctx, "SELECT "+bookingColumns+" FROM bookings WHERE user_id=? ORDER BY created_at DESC,id DESC LIMIT 50", caller(c).ID)
	if err != nil {
		respondError(c, err)
		return
	}
	defer rows.Close()
	result := make([]bookingView, 0)
	for rows.Next() {
		b, err := scanBooking(rows)
		if err != nil {
			respondError(c, err)
			return
		}
		result = append(result, b)
	}
	if err := rows.Err(); err != nil {
		respondError(c, err)
		return
	}
	for i := range result {
		result[i].Seats, err = bookingSeats(ctx, a.db, result[i].ID)
		if err != nil {
			respondError(c, err)
			return
		}
	}
	c.JSON(200, result)
}

func (a *App) cancelBooking(c *gin.Context) {
	id, ok := positiveID(c, "bookingId")
	if !ok {
		return
	}
	ctx, user := c.Request.Context(), caller(c).ID
	var b bookingView
	err := transact(ctx, a.db, func(tx *sql.Tx) error {
		var err error
		b, err = scanBooking(tx.QueryRowContext(ctx, "SELECT "+bookingColumns+" FROM bookings WHERE id=? AND user_id=? FOR UPDATE", id, user))
		if err != nil {
			return err
		}
		if b.Status == "CANCELLED" {
			return nil
		}
		if b.Status != "HELD" {
			return failure{409, "Only held bookings can be cancelled"}
		}
		return release(ctx, tx, b, "CANCELLED")
	})
	if err != nil {
		respondError(c, err)
		return
	}
	a.seatsChanged(b.EventID)
	b, err = a.findBooking(ctx, a.db, id, user)
	if err != nil {
		respondError(c, err)
		return
	}
	c.JSON(200, b)
}

func release(ctx context.Context, tx *sql.Tx, b bookingView, status string) error {
	if _, err := tx.ExecContext(ctx, "UPDATE seats SET status='AVAILABLE',booking_id=NULL,hold_expires_at=NULL,version=version+1 WHERE booking_id=?", b.ID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE booking_seats SET active=FALSE WHERE booking_id=?", b.ID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE bookings SET status=?,updated_at=UTC_TIMESTAMP(6),version=version+1 WHERE id=?", status, b.ID); err != nil {
		return err
	}
	kind, message := "BookingCancelled", "Your booking was cancelled and its seats were released."
	if status == "EXPIRED" {
		kind, message = "BookingExpired", "Your hold expired and the seats were released."
	}
	return recordNotification(ctx, tx, b, kind, message)
}

func (a *App) expire(ctx context.Context) error {
	changed := make(map[int64]bool)
	for done := 0; done < 200; done++ {
		var found bool
		err := transact(ctx, a.db, func(tx *sql.Tx) error {
			b, err := scanBooking(tx.QueryRowContext(ctx, "SELECT "+bookingColumns+
				" FROM bookings WHERE status='HELD' AND expires_at<=UTC_TIMESTAMP(6) ORDER BY expires_at,id LIMIT 1 FOR UPDATE SKIP LOCKED"))
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			found = true
			if err := release(ctx, tx, b, "EXPIRED"); err != nil {
				return err
			}
			changed[b.EventID] = true
			return nil
		})
		if err != nil || !found {
			for id := range changed {
				a.seatsChanged(id)
			}
			return err
		}
	}
	for id := range changed {
		a.seatsChanged(id)
	}
	return nil
}

func recordNotification(ctx context.Context, tx *sql.Tx, b bookingView, kind, message string) error {
	emailStatus := "NONE"
	if b.Email != nil {
		emailStatus = "LOGGED"
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO notifications(booking_id,user_id,type,message,email_to,email_status)
		VALUES(?,?,?,?,?,?) ON DUPLICATE KEY UPDATE booking_id=booking_id`, b.ID, b.UserID, kind, message, b.Email, emailStatus)
	return err
}
