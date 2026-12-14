package seatlock

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

const (
	stripePaymentToken = "stripe_checkout"
	stripeCloseAfter   = 30 * time.Minute
	stripeCreateLimit  = 23 * time.Hour
)

var stripeEventID = regexp.MustCompile("^evt_[A-Za-z0-9]+$")
var stripeIntentID = regexp.MustCompile("^pi_[A-Za-z0-9]+$")
var errStripeMismatch = errors.New("Stripe Session does not match the SeatLock payment")

func newStripeClient(cfg *Config) (*stripeClient, error) {
	if cfg.StripeKey == "" && cfg.StripeWebhookSecret == "" && cfg.StripeReturnOrigin == "" {
		return nil, nil
	}
	testKey := strings.HasPrefix(cfg.StripeKey, "sk_test_") || strings.HasPrefix(cfg.StripeKey, "rk_test_") ||
		strings.HasPrefix(cfg.StripeKey, "rkcs_test_")
	if !testKey || !strings.HasPrefix(cfg.StripeWebhookSecret, "whsec_") {
		return nil, errors.New("Stripe requires a test secret key and a webhook signing secret")
	}
	origin, err := url.Parse(cfg.StripeReturnOrigin)
	if err != nil || origin.Hostname() == "" || origin.User != nil || origin.RawQuery != "" ||
		origin.ForceQuery || origin.Fragment != "" || (origin.Path != "" && origin.Path != "/") {
		return nil, errors.New("STRIPE_RETURN_ORIGIN must be a site origin")
	}
	host := origin.Hostname()
	local := host == "localhost" || host == "127.0.0.1" || host == "::1"
	if origin.Scheme != "https" && !(origin.Scheme == "http" && local) {
		return nil, errors.New("STRIPE_RETURN_ORIGIN requires HTTPS or loopback HTTP")
	}
	cfg.StripeReturnOrigin = origin.Scheme + "://" + origin.Host
	client := &http.Client{
		Timeout:   5 * time.Second,
		Transport: cfg.stripeTransport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return &stripeClient{key: cfg.StripeKey, endpoint: stripeAPI, http: client}, nil
}

type stripeCheckout struct {
	paymentID, bookingID, amount                  int64
	reference, currency, returnURL, paymentStatus string
	sessionID                                     sql.NullString
	closeAfter                                    time.Time
}

const stripeCheckoutQuery = `SELECT s.payment_id,p.booking_id,p.amount_cents,s.reference_id,s.currency,s.return_url,
	p.status,s.session_id,s.close_after FROM stripe_checkouts s JOIN payments p ON p.id=s.payment_id`

func scanStripeCheckout(row scanner) (stripeCheckout, error) {
	var s stripeCheckout
	err := row.Scan(&s.paymentID, &s.bookingID, &s.amount, &s.reference, &s.currency, &s.returnURL,
		&s.paymentStatus, &s.sessionID, &s.closeAfter)
	return s, err
}

func (a *App) stripeCheckoutByPayment(ctx context.Context, paymentID int64) (stripeCheckout, error) {
	return scanStripeCheckout(a.db.QueryRowContext(ctx, stripeCheckoutQuery+" WHERE s.payment_id=?", paymentID))
}

func (a *App) paymentOptions(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"stripe": a.stripe != nil})
}

func (a *App) bookingPayment(c *gin.Context) {
	id, ok := positiveID(c, "bookingId")
	if !ok {
		return
	}
	p, err := scanPayment(a.db.QueryRowContext(c.Request.Context(), "SELECT "+paymentColumns+paymentSource+
		" JOIN bookings b ON b.id=p.booking_id WHERE b.id=? AND b.user_id=? ORDER BY p.id DESC LIMIT 1", id, caller(c).ID))
	if err != nil {
		respondError(c, err)
		return
	}
	c.JSON(http.StatusOK, p)
}

func (a *App) insertStripeCheckout(ctx context.Context, tx *sql.Tx, paymentID, bookingID int64, now time.Time) error {
	reference, err := randomString(24)
	if err != nil {
		return err
	}
	returnURL := fmt.Sprintf("%s/checkout.html?booking=%d", a.config.StripeReturnOrigin, bookingID)
	_, err = tx.ExecContext(ctx, `INSERT INTO stripe_checkouts(payment_id,reference_id,currency,return_url,close_after,next_check_at)
		VALUES(?,?,?,?,?,?)`, paymentID, "seatlock-"+reference, stripeCurrency, returnURL, now.Add(stripeCloseAfter), now.Add(30*time.Second))
	return err
}

func (s stripeCheckout) matches(session stripeSession) bool {
	return !session.Live && stripeSessionID.MatchString(session.ID) && session.Mode == "payment" &&
		session.Reference == s.reference && session.Currency == s.currency && session.Amount == s.amount &&
		(!s.sessionID.Valid || s.sessionID.String == session.ID)
}

func (a *App) processStripeCheckout(ctx context.Context, checkout stripeCheckout) error {
	if checkout.paymentStatus != "PENDING" {
		return nil
	}
	if a.stripe == nil {
		return errors.New("Stripe checkout is disabled with a payment pending")
	}

	var session stripeSession
	var err error
	if checkout.sessionID.Valid {
		session, err = a.stripe.retrieve(ctx, checkout.sessionID.String)
	} else {
		if time.Now().After(checkout.closeAfter.Add(stripeCreateLimit - stripeCloseAfter)) {
			_, err = a.db.ExecContext(ctx, `UPDATE stripe_checkouts
				SET review_reason='Checkout creation result is unknown' WHERE payment_id=? AND session_id IS NULL`, checkout.paymentID)
			if err == nil {
				log.Printf("Stripe payment %d requires review: Checkout creation result is unknown", checkout.paymentID)
			}
			return err
		}
		session, err = a.stripe.create(ctx, checkout.reference, checkout.returnURL, checkout.amount)
	}
	if err != nil {
		return err
	}
	if !checkout.matches(session) {
		return errStripeMismatch
	}
	if session.Status == "open" && !time.Now().Before(checkout.closeAfter) {
		// Save the Session ID before expiration so a failed call can be reconciled
		// with a GET, even when Create replayed its original open response.
		if err := a.applyStripeSession(ctx, checkout, session, ""); err != nil {
			return err
		}
		closed, err := a.stripe.expire(ctx, session.ID)
		if err != nil {
			return err
		}
		if closed.ID != session.ID {
			return errStripeMismatch
		}
		session = closed
	}
	return a.applyStripeSession(ctx, checkout, session, "")
}

func stripeHostedURL(session stripeSession) (string, error) {
	u, err := url.Parse(session.URL)
	if err != nil || u.Scheme != "https" || u.Host != "checkout.stripe.com" || u.User != nil ||
		u.Path != "/c/pay/"+session.ID {
		return "", errors.New("Stripe returned an invalid hosted Checkout URL")
	}
	return session.URL, nil
}

// applyStripeSession commits the event ID and all fulfillment changes together.
// Callers retrieve the current Stripe object before entering the transaction.
func (a *App) applyStripeSession(ctx context.Context, checkout stripeCheckout, session stripeSession, eventID string) error {
	if !checkout.matches(session) {
		return errStripeMismatch
	}
	var changed int64
	var review bool
	err := transact(ctx, a.db, func(tx *sql.Tx) error {
		b, err := scanBooking(tx.QueryRowContext(ctx, "SELECT "+bookingColumns+" FROM bookings WHERE id=? FOR UPDATE", checkout.bookingID))
		if err != nil {
			return err
		}
		current, err := scanStripeCheckout(tx.QueryRowContext(ctx, stripeCheckoutQuery+" WHERE s.payment_id=? FOR UPDATE", checkout.paymentID))
		if err != nil {
			return err
		}
		if !current.matches(session) {
			return errStripeMismatch
		}
		if eventID != "" {
			var applied bool
			err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM processed_messages WHERE consumer='stripe-checkout' AND message_id=?)`, eventID).Scan(&applied)
			if err != nil || applied {
				return err
			}
		}

		changed, review = 0, false
		if session.Status == "complete" && session.Payment == "paid" {
			changed, review, err = settleStripePayment(ctx, tx, current, b, session)
		} else if current.paymentStatus == "PENDING" {
			changed, err = updateUnpaidStripeSession(ctx, tx, current, b, session)
		}
		if err != nil {
			return err
		}
		if eventID != "" {
			_, err = tx.ExecContext(ctx, "INSERT INTO processed_messages(consumer,message_id) VALUES('stripe-checkout',?)", eventID)
		}
		return err
	})
	if err == nil && changed != 0 {
		a.seatsChanged(changed)
	}
	if err == nil && review {
		log.Printf("Stripe payment %d requires review: paid after SeatLock lost the reservation", checkout.paymentID)
	}
	return err
}

func settleStripePayment(ctx context.Context, tx *sql.Tx, checkout stripeCheckout, b bookingView, session stripeSession) (int64, bool, error) {
	if !stripeIntentID.MatchString(session.Intent) || len(session.Intent) > 100 {
		return 0, false, errStripeMismatch
	}
	if checkout.paymentStatus == "SUCCEEDED" {
		var intent sql.NullString
		err := tx.QueryRowContext(ctx, "SELECT intent_id FROM stripe_checkouts WHERE payment_id=?", checkout.paymentID).Scan(&intent)
		if err == nil && (!intent.Valid || intent.String != session.Intent) {
			err = errStripeMismatch
		}
		return 0, false, err
	}
	var holds bool
	err := tx.QueryRowContext(ctx, `SELECT COUNT(*) > 0 AND COUNT(*) = SUM(bs.active AND s.booking_id <=> ? AND s.status='HELD')
		FROM booking_seats bs JOIN seats s ON s.id=bs.seat_id WHERE bs.booking_id=?`, b.ID, b.ID).Scan(&holds)
	if err != nil {
		return 0, false, err
	}
	review := checkout.paymentStatus != "PENDING" || b.Status != "PAYMENT_PENDING" || !holds
	var reason any
	if review {
		reason = "Paid after reservation was released"
	}
	_, err = tx.ExecContext(ctx, `UPDATE stripe_checkouts SET session_id=?,intent_id=?,checkout_url=NULL,review_reason=?
		WHERE payment_id=?`, session.ID, session.Intent, reason, checkout.paymentID)
	if err != nil || review {
		return 0, review, err
	}
	if err := confirmBooking(ctx, tx, b, checkout.paymentID, session.Intent); err != nil {
		return 0, false, err
	}
	return b.EventID, false, nil
}

func updateUnpaidStripeSession(ctx context.Context, tx *sql.Tx, checkout stripeCheckout, b bookingView, session stripeSession) (int64, error) {
	var hostedURL any
	var reason any
	switch {
	case session.Status == "open" && session.Payment == "unpaid":
		if time.Now().Before(checkout.closeAfter) {
			link, err := stripeHostedURL(session)
			if err != nil {
				return 0, err
			}
			hostedURL = link
		}
	case session.Status == "expired" && session.Payment == "unpaid":
	default:
		reason = "Stripe payment status requires reconciliation"
	}
	_, err := tx.ExecContext(ctx, `UPDATE stripe_checkouts SET session_id=?,checkout_url=?,review_reason=?
		WHERE payment_id=?`, session.ID, hostedURL, reason, checkout.paymentID)
	if err != nil {
		return 0, err
	}
	if reason != nil {
		log.Printf("Stripe payment %d remains pending (Session %s, payment %s)", checkout.paymentID, session.Status, session.Payment)
	}
	if session.Status != "expired" || session.Payment != "unpaid" || b.Status != "PAYMENT_PENDING" {
		return 0, nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE payments SET status='FAILED',failure_reason='Stripe Checkout expired',
		updated_at=UTC_TIMESTAMP(6) WHERE id=?`, checkout.paymentID); err != nil {
		return 0, err
	}
	return b.EventID, release(ctx, tx, b, "EXPIRED")
}

func (a *App) reconcileStripe(ctx context.Context) error {
	rows, err := a.db.QueryContext(ctx, `SELECT s.payment_id FROM stripe_checkouts s JOIN payments p ON p.id=s.payment_id
		WHERE p.status='PENDING' AND s.next_check_at<=UTC_TIMESTAMP(6) ORDER BY s.next_check_at,s.payment_id LIMIT 20`)
	if err != nil {
		return err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, id := range ids {
		checkout, err := a.stripeCheckoutByPayment(ctx, id)
		if err != nil {
			return err
		}
		if _, err := a.db.ExecContext(ctx, `UPDATE stripe_checkouts SET next_check_at=UTC_TIMESTAMP(6)+INTERVAL 30 SECOND
			WHERE payment_id=?`, id); err != nil {
			return err
		}
		if err := a.processStripeCheckout(ctx, checkout); err != nil {
			log.Printf("Stripe payment %d will be reconciled again: %v", id, err)
		}
	}
	return ctx.Err()
}

func (a *App) stripeWebhook(c *gin.Context) {
	if a.stripe == nil {
		problem(c, http.StatusNotFound, "Stripe test checkout is disabled")
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20))
	if err != nil || !validStripeSignature(raw, c.GetHeader("Stripe-Signature"), a.config.StripeWebhookSecret, time.Now()) {
		problem(c, http.StatusBadRequest, "Invalid Stripe webhook signature or body")
		return
	}

	var event struct {
		ID   string
		Type string
		Live bool `json:"livemode"`
		Data struct {
			Object stripeSession
		}
	}
	if err := json.Unmarshal(raw, &event); err != nil || event.Live || len(event.ID) > 100 || !stripeEventID.MatchString(event.ID) {
		problem(c, http.StatusBadRequest, "Invalid Stripe test event")
		return
	}
	switch event.Type {
	case "checkout.session.completed", "checkout.session.async_payment_succeeded", "checkout.session.async_payment_failed", "checkout.session.expired":
	default:
		c.Status(http.StatusNoContent)
		return
	}

	ctx := c.Request.Context()
	var applied bool
	if err := a.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM processed_messages WHERE consumer='stripe-checkout' AND message_id=?)", event.ID).Scan(&applied); err != nil {
		respondError(c, err)
		return
	}
	if applied {
		c.Status(http.StatusNoContent)
		return
	}
	reported := event.Data.Object
	checkout, err := scanStripeCheckout(a.db.QueryRowContext(ctx, stripeCheckoutQuery+" WHERE s.reference_id=?", reported.Reference))
	if errors.Is(err, sql.ErrNoRows) {
		c.Status(http.StatusNoContent)
		return
	}
	if err != nil {
		respondError(c, err)
		return
	}
	if !checkout.matches(reported) {
		problem(c, http.StatusBadRequest, errStripeMismatch.Error())
		return
	}
	session, err := a.stripe.retrieve(ctx, reported.ID)
	if err == nil && session.ID != reported.ID {
		err = errStripeMismatch
	}
	if err == nil {
		err = a.applyStripeSession(ctx, checkout, session, event.ID)
	}
	if errors.Is(err, errStripeMismatch) {
		problem(c, http.StatusBadRequest, errStripeMismatch.Error())
		return
	}
	if err != nil {
		respondError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}
