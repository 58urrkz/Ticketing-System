package seatlock

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type stripeTestTransport struct{ target *url.URL }

func (s stripeTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	request := req.Clone(req.Context())
	request.URL.Scheme, request.URL.Host = s.target.Scheme, s.target.Host
	return http.DefaultTransport.RoundTrip(request)
}

func TestMySQLStripeCheckout(t *testing.T) {
	const webhookSecret = "whsec_local_test"
	runID := fmt.Sprintf("%x", time.Now().UnixNano())
	var mu sync.Mutex
	sessions := make(map[string]stripeSession)
	created := make(map[string]stripeSession)
	refs := make(map[string]string)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		const endpoint = "/v1/checkout/sessions"
		var session stripeSession
		if r.Method == http.MethodPost && r.URL.Path == endpoint {
			if err := r.ParseForm(); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			ref := r.Form.Get("client_reference_id")
			amount, _ := strconv.ParseInt(r.Form.Get("line_items[0][price_data][unit_amount]"), 10, 64)
			if ref == "" || ref != r.Header.Get("Idempotency-Key") || amount != 2500 ||
				r.Form.Get("line_items[0][price_data][currency]") != "inr" ||
				!strings.HasSuffix(r.Form.Get("success_url"), "&stripe=success") ||
				!strings.HasSuffix(r.Form.Get("cancel_url"), "&stripe=cancel") {
				http.Error(w, "invalid Checkout request", 400)
				return
			}
			id := refs[ref]
			if id == "" {
				id = fmt.Sprintf("cs_test_SeatLock%s%d", runID, len(refs)+1)
				refs[ref] = id
				sessions[id] = stripeSession{ID: id, Reference: ref, Currency: "inr", Amount: amount,
					Mode: "payment", Status: "open", Payment: "unpaid", URL: "https://checkout.stripe.com/c/pay/" + id}
				created[id] = sessions[id]
			}
			session = created[id]
		} else {
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, endpoint+"/"), "/expire")
			session = sessions[id]
			if session.ID == "" {
				http.NotFound(w, r)
				return
			}
			if r.Method == http.MethodPost {
				if session.Status != "open" {
					http.Error(w, "Session already closed", 409)
					return
				}
				session.Status, session.URL = "expired", ""
				sessions[id] = session
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(session)
	}))
	defer provider.Close()
	target, err := url.Parse(provider.URL)
	if err != nil {
		t.Fatal(err)
	}
	app, ctx := configuredIntegrationApp(t, func(cfg *Config) {
		cfg.StripeKey, cfg.StripeWebhookSecret = "rkcs_test_local", webhookSecret
		cfg.StripeReturnOrigin = "http://127.0.0.1:8082"
		cfg.stripeTransport = stripeTestTransport{target}
	})
	handler := app.Handler()
	eventID, seats := testSeats(t, ctx, app)
	start := func(index int) (bookingView, stripeCheckout, stripeSession) {
		t.Helper()
		login := decodeAPI[previewLogin](t, callAPI(t, handler, "POST", "/api/auth/register", "", map[string]string{
			"name": "Sandbox buyer", "email": fmt.Sprintf("sandbox-%d-%d@example.test", eventID, index), "password": "local-sandbox-password",
		}, 201))
		order := decodeAPI[bookingView](t, callAPI(t, handler, "POST", "/api/bookings", login.Token,
			holdRequest{EventID: eventID, SeatIDs: []int64{seats[index].ID}}, 201))
		path := fmt.Sprintf("/api/bookings/%d/payments", order.ID)
		pay := map[string]string{"paymentToken": stripePaymentToken}
		payment := decodeAPI[paymentView](t, callAPI(t, handler, "POST", path, login.Token, pay, 202))
		replay := decodeAPI[paymentView](t, callAPI(t, handler, "POST", path, login.Token, pay, 202))
		if payment.Channel != "stripe" || replay.ID != payment.ID {
			t.Fatalf("unexpected sandbox payment or replay: %+v %+v", payment, replay)
		}
		for deadline := time.Now().Add(4 * time.Second); time.Now().Before(deadline); time.Sleep(30 * time.Millisecond) {
			view := decodeAPI[paymentView](t, callAPI(t, handler, "GET", fmt.Sprintf("/api/bookings/%d/payment", order.ID), login.Token, nil, 200))
			if view.CheckoutURL == nil {
				continue
			}
			checkout, err := app.stripeCheckoutByPayment(ctx, payment.ID)
			if err != nil || !checkout.sessionID.Valid {
				t.Fatalf("Checkout Session missing: %+v %v", checkout, err)
			}
			mu.Lock()
			session := sessions[checkout.sessionID.String]
			mu.Unlock()
			return order, checkout, session
		}
		t.Fatal("Stripe checkout URL was not published")
		return bookingView{}, stripeCheckout{}, stripeSession{}
	}

	deliver := func(id, eventType string, session stripeSession, secret string, timestamp time.Time, want int) {
		t.Helper()
		body, err := json.Marshal(map[string]any{"id": id + runID, "type": eventType, "data": map[string]any{"object": session}})
		if err != nil {
			t.Fatal(err)
		}
		signature := hmac.New(sha256.New, []byte(secret))
		fmt.Fprintf(signature, "%d.", timestamp.Unix())
		signature.Write(body)
		req := httptest.NewRequest(http.MethodPost, "/api/webhooks/stripe", bytes.NewReader(body))
		req.Header.Set("Stripe-Signature", fmt.Sprintf("t=%d,v1=%x", timestamp.Unix(), signature.Sum(nil)))
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		if res.Code != want {
			t.Fatalf("webhook %s: expected %d, got %d, %s", id, want, res.Code, res.Body.String())
		}
	}

	markPaid := func(session stripeSession, intent string) stripeSession {
		session.Status, session.Payment, session.Intent, session.URL = "complete", "paid", intent+runID, ""
		mu.Lock()
		sessions[session.ID] = session
		mu.Unlock()
		return session
	}

	var deliveries, ticketCount int
	order, _, session := start(0)
	paid := markPaid(session, "pi_SeatLockPaid")
	deliver("evt_badSignature", "checkout.session.completed", paid, "wrong", time.Now(), 400)
	deliver("evt_stale", "checkout.session.completed", paid, webhookSecret, time.Now().Add(-10*time.Minute), 400)
	mismatch := paid
	mismatch.Amount++
	deliver("evt_badAmount", "checkout.session.completed", mismatch, webhookSecret, time.Now(), 400)
	mismatch = paid
	mismatch.Currency = "usd"
	deliver("evt_badCurrency", "checkout.session.completed", mismatch, webhookSecret, time.Now(), 400)
	var status string
	if err := app.db.QueryRowContext(ctx, "SELECT status FROM bookings WHERE id=?", order.ID).Scan(&status); err != nil || status != "PAYMENT_PENDING" {
		t.Fatalf("invalid callbacks changed the booking: %s %v", status, err)
	}
	deliver("evt_paid", "checkout.session.completed", paid, webhookSecret, time.Now(), 204)
	deliver("evt_paid", "checkout.session.completed", paid, webhookSecret, time.Now(), 204)
	// An earlier expired event cannot overwrite the provider's current paid result.
	outOfOrder := session
	outOfOrder.Status = "expired"
	deliver("evt_outOfOrder", "checkout.session.expired", outOfOrder, webhookSecret, time.Now(), 204)
	awaitState(t, ctx, app, order.ID, "CONFIRMED")
	if err := app.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM tickets WHERE booking_id=?", order.ID).Scan(&ticketCount); err != nil || ticketCount != 1 {
		t.Fatalf("expected one issued ticket: %d %v", ticketCount, err)
	}
	if err := app.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM processed_messages WHERE consumer='stripe-checkout' AND message_id=?", "evt_paid"+runID).Scan(&deliveries); err != nil || deliveries != 1 {
		t.Fatalf("expected one durable webhook record: %d %v", deliveries, err)
	}

	order, checkout, session := start(1)
	markPaid(session, "pi_SeatLockReconciled")
	if _, err := app.db.ExecContext(ctx, "UPDATE stripe_checkouts SET next_check_at=UTC_TIMESTAMP(6) WHERE payment_id=?", checkout.paymentID); err != nil {
		t.Fatal(err)
	}
	if err := app.reconcileStripe(ctx); err != nil {
		t.Fatal(err)
	}
	awaitState(t, ctx, app, order.ID, "CONFIRMED")

	order, checkout, session = start(2)
	if _, err := app.db.ExecContext(ctx, "UPDATE stripe_checkouts SET close_after=UTC_TIMESTAMP(6)-INTERVAL 1 SECOND WHERE payment_id=?", checkout.paymentID); err != nil {
		t.Fatal(err)
	}
	checkout, err = app.stripeCheckoutByPayment(ctx, checkout.paymentID)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.processStripeCheckout(ctx, checkout); err != nil {
		t.Fatal(err)
	}
	awaitState(t, ctx, app, order.ID, "EXPIRED")
	replacement, _, err := app.reserve(ctx, "stripe-replacement", fmt.Sprintf("stripe-replacement-%d", eventID),
		holdRequest{EventID: eventID, SeatIDs: []int64{seats[2].ID}})
	if err != nil {
		t.Fatalf("could not reserve the released seat: %v", err)
	}
	late := markPaid(session, "pi_SeatLockLate")
	deliver("evt_late", "checkout.session.completed", late, webhookSecret, time.Now(), 204)
	awaitState(t, ctx, app, replacement.ID, "HELD")
	var issue string
	if err := app.db.QueryRowContext(ctx, "SELECT review_reason FROM stripe_checkouts WHERE payment_id=?", checkout.paymentID).Scan(&issue); err != nil || issue == "" {
		t.Fatalf("late payment was not flagged for review: %q %v", issue, err)
	}
	if err := app.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM tickets WHERE booking_id=?", order.ID).Scan(&ticketCount); err != nil || ticketCount != 0 {
		t.Fatalf("unallocated reservation acquired a ticket: %d %v", ticketCount, err)
	}

	// Reproduce a lost response before SeatLock saved the Session ID, followed
	// by an older create response and a conflicting expire request from Stripe.
	order, checkout, session = start(3)
	markPaid(session, "pi_SeatLockAfterLostResponse")
	if _, err := app.db.ExecContext(ctx, "UPDATE stripe_checkouts SET session_id=NULL, close_after=UTC_TIMESTAMP(6)-INTERVAL 1 SECOND WHERE payment_id=?", checkout.paymentID); err != nil {
		t.Fatal(err)
	}
	checkout, err = app.stripeCheckoutByPayment(ctx, checkout.paymentID)
	if err != nil || checkout.sessionID.Valid {
		t.Fatalf("expected an unrecorded checkout after the lost response: %+v %v", checkout, err)
	}
	if err := app.processStripeCheckout(ctx, checkout); err == nil {
		t.Fatal("expected the already-completed Checkout Session to refuse expiration")
	}
	var savedSession string
	var hasCheckoutURL bool
	if err := app.db.QueryRowContext(ctx, "SELECT COALESCE(session_id,''),checkout_url IS NOT NULL FROM stripe_checkouts WHERE payment_id=?", checkout.paymentID).
		Scan(&savedSession, &hasCheckoutURL); err != nil || savedSession != session.ID || hasCheckoutURL {
		t.Fatalf("expected Session ID for retry and no payment link: %q %v %v", savedSession, hasCheckoutURL, err)
	}
	awaitState(t, ctx, app, order.ID, "PAYMENT_PENDING")
	if _, err := app.db.ExecContext(ctx, "UPDATE stripe_checkouts SET next_check_at=UTC_TIMESTAMP(6) WHERE payment_id=?", checkout.paymentID); err != nil {
		t.Fatal(err)
	}
	if err := app.reconcileStripe(ctx); err != nil {
		t.Fatal(err)
	}
	awaitState(t, ctx, app, order.ID, "CONFIRMED")
	if err := app.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM tickets WHERE booking_id=?", order.ID).Scan(&ticketCount); err != nil || ticketCount != 1 {
		t.Fatalf("reconciliation after failed expiration issued %d tickets: %v", ticketCount, err)
	}
}
