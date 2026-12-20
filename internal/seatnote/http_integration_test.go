package seatnote

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

type previewLogin struct {
	Token string   `json:"token"`
	User  userView `json:"user"`
}

func callAPI(t *testing.T, handler http.Handler, method, path, token string, body any, want int) []byte {
	t.Helper()
	var data []byte
	if body != nil {
		var err error
		data, err = json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(data))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if path == "/api/bookings" && method == "POST" {
		req.Header.Set("Idempotency-Key", "hold-"+token[len(token)-16:])
	}
	if strings.HasSuffix(path, "/payments") && method == "POST" {
		req.Header.Set("Idempotency-Key", fmt.Sprintf("pay-%s-%s", path, token[len(token)-16:]))
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != want {
		t.Fatalf("%s %s: expected %d, got %d: %s", method, path, want, rec.Code, rec.Body.String())
	}
	return rec.Body.Bytes()
}

func decodeAPI[T any](t *testing.T, data []byte) T {
	t.Helper()
	var result T
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestMySQLHTTPQueueTicketsAndSSE(t *testing.T) {
	app, ctx := integrationApp(t)
	handler := app.Handler()
	event, seats := testSeats(t, ctx, app)
	email := fmt.Sprintf("go-preview-%d@example.test", event)
	password := "local-preview-test-password"
	signup := map[string]string{"name": "Preview", "email": email, "password": password}
	login := decodeAPI[previewLogin](t, callAPI(t, handler, "POST", "/api/auth/register", "", signup, 201))
	path := fmt.Sprintf("/api/events/%d/seats/stream", event)
	server := httptest.NewServer(handler)
	defer server.Close()
	streamCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(streamCtx, "GET", server.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != 200 || !strings.HasPrefix(response.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("SSE response: %d %v", response.StatusCode, response.Header)
	}
	stream := bufio.NewScanner(response.Body)
	readEvent := func(status string) {
		t.Helper()
		for stream.Scan() {
			if strings.HasPrefix(stream.Text(), "data:") && strings.Contains(stream.Text(), `"status":"`+status+`"`) {
				return
			}
		}
		t.Fatalf("SSE did not report %s: %v", status, stream.Err())
	}
	readEvent("AVAILABLE")

	order := decodeAPI[bookingView](t, callAPI(t, handler, "POST", "/api/bookings", login.Token,
		holdRequest{EventID: event, SeatIDs: []int64{seats[0].ID}}, 201))
	readEvent("HELD")
	payment := decodeAPI[paymentView](t, callAPI(t, handler, "POST", fmt.Sprintf("/api/bookings/%d/payments", order.ID), login.Token,
		map[string]string{"paymentToken": "tok_visa"}, 202))
	if payment.BookingID != order.ID {
		t.Fatalf("unexpected payment: %+v", payment)
	}
	awaitState(t, ctx, app, order.ID, "CONFIRMED")
	confirmed := decodeAPI[paymentView](t, callAPI(t, handler, "GET", fmt.Sprintf("/api/payments/%d", payment.ID), login.Token, nil, 200))
	if confirmed.Status != "SUCCEEDED" {
		t.Fatalf("unexpected payment status: %+v", confirmed)
	}
	tickets := decodeAPI[[]ticketView](t, callAPI(t, handler, "GET", "/api/tickets", login.Token, nil, 200))
	if len(tickets) != 1 {
		t.Fatalf("tickets=%v", tickets)
	}
	png := callAPI(t, handler, "GET", fmt.Sprintf("/api/tickets/%d/qr.png", tickets[0].ID), login.Token, nil, 200)

	if _, err := app.db.ExecContext(ctx, "UPDATE users SET role='ADMIN' WHERE email=?", email); err != nil {
		t.Fatal(err)
	}
	admin := decodeAPI[previewLogin](t, callAPI(t, handler, "POST", "/api/auth/login", "", signup, 200))
	var form bytes.Buffer
	writer := multipart.NewWriter(&form)
	file, err := writer.CreateFormFile("image", "ticket.png")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(file, bytes.NewReader(png)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	scan := httptest.NewRequest("POST", "/api/tickets/check-in/scan", &form)
	scan.Header.Set("Content-Type", writer.FormDataContentType())
	scan.Header.Set("Authorization", "Bearer "+admin.Token)
	check := httptest.NewRecorder()
	handler.ServeHTTP(check, scan)
	if check.Code != 200 || !bytes.Contains(check.Body.Bytes(), []byte(`"result":"ADMITTED"`)) {
		t.Fatalf("QR check-in: %d %s", check.Code, check.Body.String())
	}
	dup := callAPI(t, handler, "POST", "/api/tickets/check-in", admin.Token,
		map[string]string{"code": tickets[0].Code}, 200)
	if !bytes.Contains(dup, []byte(`"result":"ALREADY_USED"`)) {
		t.Fatalf("repeat check-in: %s", dup)
	}

	if _, err := app.db.ExecContext(ctx, "UPDATE events SET queue_enabled=TRUE WHERE id=?", event); err != nil {
		t.Fatal(err)
	}
	req := holdRequest{EventID: event, SeatIDs: []int64{seats[1].ID}}
	callAPI(t, handler, "POST", "/api/bookings", admin.Token, req, 403)
	queuePath := fmt.Sprintf("/api/events/%d/queue", event)
	callAPI(t, handler, "POST", queuePath, admin.Token, nil, 200)
	if err := app.admitWaiting(ctx); err != nil {
		t.Fatal(err)
	}
	queued := decodeAPI[struct{ State, AdmissionToken string }](t, callAPI(t, handler, "GET", queuePath, admin.Token, nil, 200))
	if queued.State != "ADMITTED" || queued.AdmissionToken == "" {
		t.Fatalf("queue status: %+v", queued)
	}
	if err := app.requireAdmission(ctx, event, admin.User.ID, queued.AdmissionToken); err != nil {
		t.Fatal(err)
	}
}

func TestKafkaPaymentRoundTrip(t *testing.T) {
	broker := os.Getenv("SEATLOCK_TEST_KAFKA")
	if broker == "" {
		t.Skip("set SEATLOCK_TEST_KAFKA to the dedicated test broker")
	}
	dsn := os.Getenv("SEATLOCK_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Fatal("SEATLOCK_TEST_MYSQL_DSN is required for Kafka integration")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	cfg := ConfigFromEnv()
	cfg.DSN, cfg.Demo, cfg.RateLimit = dsn, false, false
	cfg.KafkaBrokers = []string{broker}
	app, err := Open(ctx, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	event, seats := testSeats(t, ctx, app)
	user := fmt.Sprintf("kafka-%d", event)
	order, _, err := app.reserve(ctx, user, "hold", holdRequest{EventID: event, SeatIDs: []int64{seats[0].ID}})
	if err != nil {
		t.Fatal(err)
	}
	payment, _, err := app.requestPayment(ctx, user, order.ID, "pay-"+user, "tok_visa")
	if err != nil {
		t.Fatal(err)
	}
	awaitState(t, ctx, app, order.ID, "CONFIRMED")
	var dispatched int
	err = app.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM outbox_events WHERE aggregate_id=? AND published_at IS NOT NULL", fmt.Sprint(order.ID)).Scan(&dispatched)
	if err != nil || dispatched != 1 {
		t.Fatalf("payment %d dispatched=%d: %v", payment.ID, dispatched, err)
	}
}
