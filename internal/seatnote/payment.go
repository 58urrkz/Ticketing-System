package seatnote

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

type paymentView struct {
	ID          int64     `json:"id"`
	BookingID   int64     `json:"bookingId"`
	Status      string    `json:"status"`
	Amount      int64     `json:"amountCents"`
	Provider    *string   `json:"providerRef"`
	Failure     *string   `json:"failureReason"`
	CreatedAt   time.Time `json:"createdAt"`
	Channel     string    `json:"channel"`
	CheckoutURL *string   `json:"checkoutUrl,omitempty"`
}

const paymentColumns = "p.id,p.booking_id,p.status,p.amount_cents,p.provider_ref,p.failure_reason,p.created_at," +
	"IF(s.payment_id IS NULL,'mock','stripe'),IF(p.status='PENDING',s.checkout_url,NULL)"
const paymentSource = " FROM payments p LEFT JOIN stripe_checkouts s ON s.payment_id=p.id"

func scanPayment(row scanner) (paymentView, error) {
	var p paymentView
	err := row.Scan(&p.ID, &p.BookingID, &p.Status, &p.Amount, &p.Provider, &p.Failure, &p.CreatedAt, &p.Channel, &p.CheckoutURL)
	return p, err
}

type paymentRequest struct {
	BookingID int64 `json:"bookingId"`
	PaymentID int64 `json:"paymentId"`
}

func (a *App) replayPayment(ctx context.Context, key, hash string) (paymentView, bool, error) {
	var id int64
	var old string
	err := a.db.QueryRowContext(ctx, "SELECT id,request_hash FROM payments WHERE idempotency_key=?", key).Scan(&id, &old)
	if errors.Is(err, sql.ErrNoRows) {
		return paymentView{}, false, nil
	}
	if err != nil {
		return paymentView{}, false, err
	}
	if old != hash {
		return paymentView{}, false, failure{422, "Idempotency-Key was already used for a different payment request"}
	}
	p, err := scanPayment(a.db.QueryRowContext(ctx, "SELECT "+paymentColumns+paymentSource+" WHERE p.id=?", id))
	return p, true, err
}

func (a *App) pay(c *gin.Context) {
	id, ok := positiveID(c, "bookingId")
	if !ok {
		return
	}
	var req struct {
		Token string `json:"paymentToken"`
	}
	if !parseBody(c, &req) {
		return
	}
	key := strings.TrimSpace(c.GetHeader("Idempotency-Key"))
	if key == "" || len(key) > 100 || strings.TrimSpace(req.Token) == "" || len(req.Token) > 100 {
		problem(c, 400, "A valid payment token and Idempotency-Key are required")
		return
	}
	ctx, user := c.Request.Context(), caller(c).ID
	p, replayed, err := a.requestPayment(ctx, user, id, key, req.Token)
	if err != nil {
		respondError(c, err)
		return
	}
	if replayed {
		c.Header("Idempotent-Replayed", "true")
	}
	c.Header("Location", fmt.Sprintf("/api/payments/%d", p.ID))
	c.JSON(202, p)
}

func (a *App) requestPayment(ctx context.Context, user string, id int64, key, token string) (paymentView, bool, error) {
	hash := requestHash([]any{user, id, token})
	if p, replayed, err := a.replayPayment(ctx, key, hash); replayed || err != nil {
		return p, replayed, err
	}
	if token == stripePaymentToken && a.stripe == nil {
		return paymentView{}, false, failure{503, "Stripe test checkout is disabled"}
	}
	var p paymentView
	err := transact(ctx, a.db, func(tx *sql.Tx) error {
		b, err := scanBooking(tx.QueryRowContext(ctx, "SELECT "+bookingColumns+" FROM bookings WHERE id=? AND user_id=? FOR UPDATE", id, user))
		if err != nil {
			return err
		}
		now := time.Now().UTC().Truncate(time.Microsecond)
		if b.Status != "HELD" || !b.ExpiresAt.After(now) {
			return failure{409, "Booking is no longer payable"}
		}
		if token == stripePaymentToken && b.Total <= 0 {
			return failure{422, "Stripe Checkout requires a positive order amount"}
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO payments(booking_id,idempotency_key,request_hash,
			amount_cents,status,payment_token,created_at,updated_at) VALUES(?,?,?,?,'PENDING',?,?,?)`,
			id, key, hash, b.Total, token, now, now)
		if err != nil {
			return err
		}
		pid, err := res.LastInsertId()
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE bookings SET status='PAYMENT_PENDING',updated_at=?,version=version+1 WHERE id=?", now, id); err != nil {
			return err
		}
		channel := "mock"
		if token == stripePaymentToken {
			if err := a.insertStripeCheckout(ctx, tx, pid, b.ID, now); err != nil {
				return err
			}
			channel = "stripe"
		}
		p = paymentView{ID: pid, BookingID: id, Status: "PENDING", Amount: b.Total, CreatedAt: now, Channel: channel}
		return enqueuePayment(ctx, tx, paymentRequest{id, pid})
	})
	if err != nil {
		if replay, replayed, replayErr := a.replayPayment(ctx, key, hash); replayed || replayErr != nil {
			return replay, replayed, replayErr
		}
	}
	return p, false, err
}

func enqueuePayment(ctx context.Context, tx *sql.Tx, req paymentRequest) error {
	data, err := json.Marshal(req)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO outbox_events(aggregate_type,aggregate_id,event_type,topic,payload)
		VALUES('Booking',?,'PaymentRequested','seatlock.payments.requested',?)`, fmt.Sprint(req.BookingID), string(data))
	return err
}

func (a *App) payment(c *gin.Context) {
	id, ok := positiveID(c, "paymentId")
	if !ok {
		return
	}
	p, err := scanPayment(a.db.QueryRowContext(c.Request.Context(), "SELECT "+paymentColumns+paymentSource+
		" JOIN bookings b ON b.id=p.booking_id WHERE p.id=? AND b.user_id=?", id, caller(c).ID))
	if err != nil {
		respondError(c, err)
		return
	}
	c.JSON(200, p)
}

type outboxItem struct {
	ID       int64
	Attempts int
	Request  paymentRequest
}

func (a *App) pendingOutbox(ctx context.Context, limit int) ([]outboxItem, error) {
	rows, err := a.db.QueryContext(ctx, `SELECT id,attempts,payload FROM outbox_events
		WHERE published_at IS NULL AND available_at<=UTC_TIMESTAMP(6) ORDER BY id LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]outboxItem, 0)
	for rows.Next() {
		var item outboxItem
		var raw []byte
		if err := rows.Scan(&item.ID, &item.Attempts, &raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &item.Request); err != nil {
			return nil, fmt.Errorf("outbox %d: %w", item.ID, err)
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (a *App) dispatch(ctx context.Context) error {
	items, err := a.pendingOutbox(ctx, 20)
	if err != nil {
		return err
	}
	for _, item := range items {
		if err := a.completePayment(ctx, item); err != nil {
			log.Printf("Outbox %d attempt %d: %v", item.ID, item.Attempts+1, err)
			delay := time.Duration(item.Attempts+1) * time.Second
			if delay > time.Minute {
				delay = time.Minute
			}
			_, retryErr := a.db.ExecContext(ctx, `UPDATE outbox_events SET attempts=attempts+1,available_at=?,
				last_error='Payment processing will retry' WHERE id=? AND published_at IS NULL`, time.Now().UTC().Add(delay), item.ID)
			if retryErr != nil {
				return errors.Join(err, retryErr)
			}
		}
	}
	return nil
}

// The fake provider and the durable result are committed together. No external
// payment calls are made while database locks are held.
func (a *App) completePayment(ctx context.Context, item outboxItem) error {
	checkout, err := a.stripeCheckoutByPayment(ctx, item.Request.PaymentID)
	if err == nil {
		if err := a.processStripeCheckout(ctx, checkout); err != nil {
			return err
		}
		_, err = a.db.ExecContext(ctx, "UPDATE outbox_events SET published_at=UTC_TIMESTAMP(6),last_error=NULL WHERE id=? AND published_at IS NULL", item.ID)
		return err
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var eventID int64
	err = transact(ctx, a.db, func(tx *sql.Tx) error {
		b, err := scanBooking(tx.QueryRowContext(ctx, "SELECT "+bookingColumns+" FROM bookings WHERE id=? FOR UPDATE", item.Request.BookingID))
		if err != nil {
			return err
		}
		var status, token string
		err = tx.QueryRowContext(ctx, "SELECT status,payment_token FROM payments WHERE id=? AND booking_id=? FOR UPDATE",
			item.Request.PaymentID, b.ID).Scan(&status, &token)
		if err != nil {
			return err
		}
		if status == "PENDING" {
			if b.Status != "PAYMENT_PENDING" {
				return fmt.Errorf("payment %d has incompatible booking status %s", item.Request.PaymentID, b.Status)
			}
			if strings.HasPrefix(token, "tok_fail") {
				if _, err := tx.ExecContext(ctx, `UPDATE payments SET status='FAILED',failure_reason='Card declined',updated_at=UTC_TIMESTAMP(6) WHERE id=?`, item.Request.PaymentID); err != nil {
					return err
				}
				if err := release(ctx, tx, b, "CANCELLED"); err != nil {
					return err
				}
			} else {
				if err := confirmBooking(ctx, tx, b, item.Request.PaymentID, fmt.Sprintf("fake_%d", item.Request.PaymentID)); err != nil {
					return err
				}
			}
			eventID = b.EventID
		}
		_, err = tx.ExecContext(ctx, "UPDATE outbox_events SET published_at=UTC_TIMESTAMP(6),last_error=NULL WHERE id=? AND published_at IS NULL", item.ID)
		return err
	})
	if err == nil && eventID != 0 {
		a.seatsChanged(eventID)
	}
	return err
}

func confirmBooking(ctx context.Context, tx *sql.Tx, b bookingView, pid int64, providerRef string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE payments SET status='SUCCEEDED',provider_ref=?,updated_at=UTC_TIMESTAMP(6)
		WHERE id=?`, providerRef, pid); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE seats SET status='BOOKED',hold_expires_at=NULL,version=version+1
		WHERE booking_id=? AND status='HELD'`, b.ID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE bookings SET status='CONFIRMED',updated_at=UTC_TIMESTAMP(6),version=version+1 WHERE id=?", b.ID); err != nil {
		return err
	}
	seats, err := bookingSeats(ctx, tx, b.ID)
	if err != nil {
		return err
	}
	for _, seat := range seats {
		code, err := randomString(16)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO tickets(booking_id,seat_id,event_id,user_id,holder_name,code)
			VALUES(?,?,?,?,?,?)`, b.ID, seat.ID, b.EventID, b.UserID, b.Name, strings.ToUpper(code)); err != nil {
			return err
		}
	}
	return recordNotification(ctx, tx, b, "BookingConfirmed", "Your booking is confirmed. Your tickets are ready.")
}

type notificationView struct {
	ID          int64     `json:"id"`
	BookingID   int64     `json:"bookingId"`
	UserID      string    `json:"userId"`
	Type        string    `json:"type"`
	Message     string    `json:"message"`
	CreatedAt   time.Time `json:"createdAt"`
	Email       *string   `json:"emailTo"`
	EmailStatus string    `json:"emailStatus"`
}

func (a *App) notifications(c *gin.Context) {
	rows, err := a.db.QueryContext(c.Request.Context(), `SELECT id,booking_id,user_id,type,message,created_at,email_to,email_status
		FROM notifications WHERE user_id=? ORDER BY created_at DESC,id DESC LIMIT 50`, caller(c).ID)
	if err != nil {
		respondError(c, err)
		return
	}
	defer rows.Close()
	items := make([]notificationView, 0)
	for rows.Next() {
		var n notificationView
		if err := rows.Scan(&n.ID, &n.BookingID, &n.UserID, &n.Type, &n.Message, &n.CreatedAt, &n.Email, &n.EmailStatus); err != nil {
			respondError(c, err)
			return
		}
		items = append(items, n)
	}
	if err := rows.Err(); err != nil {
		respondError(c, err)
		return
	}
	c.JSON(200, items)
}
