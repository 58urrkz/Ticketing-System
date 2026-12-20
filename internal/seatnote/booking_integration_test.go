package seatnote

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"
)

func integrationApp(t *testing.T) (*App, context.Context) {
	t.Helper()
	return configuredIntegrationApp(t, nil)
}

func configuredIntegrationApp(t *testing.T, configure func(*Config)) (*App, context.Context) {
	t.Helper()
	dsn := os.Getenv("SEATLOCK_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("set SEATLOCK_TEST_MYSQL_DSN to a dedicated MySQL 8.4 test database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	t.Cleanup(cancel)
	cfg := ConfigFromEnv()
	cfg.DSN, cfg.Demo, cfg.RateLimit = dsn, false, false
	cfg.AdminEmail, cfg.AdminPassword = "", ""
	cfg.LockingStrategy = "PESSIMISTIC"
	if configure != nil {
		configure(&cfg)
	}
	app, err := Open(ctx, cfg, fstest.MapFS{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	return app, ctx
}

func testSeats(t *testing.T, ctx context.Context, app *App) (int64, []seatView) {
	t.Helper()
	id, err := app.insertEvent(ctx, eventRequest{
		Name: "Go test " + t.Name(), Venue: "Test venue", StartsAt: time.Now().Add(time.Hour),
		Sections: []sectionRequest{{Name: "A", Rows: 1, SeatsPerRow: 8, Price: 2500}},
	})
	if err != nil {
		t.Fatal(err)
	}
	seats, err := app.readSeatMap(ctx, id)
	if err != nil || len(seats) != 8 {
		t.Fatalf("seats: %v, %v", seats, err)
	}
	return id, seats
}

func isFailure(err error, status int) bool {
	var f failure
	return errors.As(err, &f) && f.status == status
}

func TestMySQLSeatStrategies(t *testing.T) {
	app, ctx := integrationApp(t)
	for _, strategy := range []string{"PESSIMISTIC", "OPTIMISTIC", "REDIS"} {
		t.Run(strategy, func(t *testing.T) {
			app.config.LockingStrategy = strategy
			event, seats := testSeats(t, ctx, app)
			start := make(chan struct{})
			outcomes := make(chan error, 30)
			var tasks sync.WaitGroup
			for i := 0; i < cap(outcomes); i++ {
				tasks.Add(1)
				go func() {
					defer tasks.Done()
					<-start
					_, _, err := app.reserve(ctx, fmt.Sprintf("test-%d-%d", event, i), "", holdRequest{EventID: event, SeatIDs: []int64{seats[0].ID}})
					outcomes <- err
				}()
			}
			close(start)
			tasks.Wait()
			close(outcomes)
			winners := 0
			for err := range outcomes {
				if err == nil {
					winners++
				} else if !isFailure(err, 409) {
					t.Errorf("expected competing request to get 409: %v", err)
				}
			}
			var ownerships int
			err := app.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM booking_seats WHERE active_seat_id=?", seats[0].ID).Scan(&ownerships)
			if err != nil || winners != 1 || ownerships != 1 {
				t.Fatalf("winners=%d, active ownerships=%d, error=%v", winners, ownerships, err)
			}
			_, _, err = app.reserve(ctx, fmt.Sprintf("batch-%d", event), "", holdRequest{EventID: event, SeatIDs: []int64{seats[0].ID, seats[1].ID}})
			if !isFailure(err, 409) {
				t.Fatalf("overlapping batch must fail, got %v", err)
			}
			state, err := app.readSeatMap(ctx, event)
			if err != nil || state[1].Status != "AVAILABLE" {
				t.Fatalf("batch partially held a seat: %v, %v", state, err)
			}
			type batchResult struct {
				owner string
				free  int64
				err   error
			}
			batches := make(chan batchResult, 2)
			ready := make(chan struct{})
			for i, ids := range [][]int64{{seats[2].ID, seats[3].ID}, {seats[3].ID, seats[4].ID}} {
				owner := fmt.Sprintf("overlap-%d-%d", event, i)
				free := seats[2+i*2].ID
				go func() {
					<-ready
					_, _, err := app.reserve(ctx, owner, "", holdRequest{EventID: event, SeatIDs: ids})
					batches <- batchResult{owner, free, err}
				}()
			}
			close(ready)
			failures := 0
			for i := 0; i < 2; i++ {
				outcome := <-batches
				if outcome.err == nil {
					continue
				}
				failures++
				var remainsFree bool
				var rows int
				err := app.db.QueryRowContext(ctx, `SELECT
					(SELECT status='AVAILABLE' FROM seats WHERE id=?),
					(SELECT COUNT(*) FROM bookings WHERE user_id=?)`, outcome.free, outcome.owner).Scan(&remainsFree, &rows)
				if !isFailure(outcome.err, 409) || err != nil || !remainsFree || rows != 0 {
					t.Fatalf("failed batch left state: outcome=%+v, free=%v, bookings=%d, error=%v", outcome, remainsFree, rows, err)
				}
			}
			if failures != 1 {
				t.Fatalf("overlapping pair should yield one failed batch, got %d", failures)
			}
		})
	}
}

func TestMySQLPaymentAndExpiry(t *testing.T) {
	app, ctx := integrationApp(t)
	event, seats := testSeats(t, ctx, app)
	user := fmt.Sprintf("payment-test-%d", event)
	req := holdRequest{EventID: event, SeatIDs: []int64{seats[0].ID}}
	order, _, err := app.reserve(ctx, user, "hold", req)
	if err != nil {
		t.Fatal(err)
	}
	replay, replayed, err := app.reserve(ctx, user, "hold", req)
	if err != nil || !replayed || replay.ID != order.ID {
		t.Fatalf("replay = %+v,%v,%v", replay, replayed, err)
	}
	var payments atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p, _, err := app.requestPayment(ctx, user, order.ID, "pay-"+user, "tok_visa")
			if err != nil {
				t.Error(err)
				return
			}
			if old := payments.Swap(p.ID); old != 0 && old != p.ID {
				t.Errorf("duplicate payment %d and %d", old, p.ID)
			}
		}()
	}
	wg.Wait()
	awaitState(t, ctx, app, order.ID, "CONFIRMED")
	var successful, tickets int
	err = app.db.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM payments WHERE booking_id=? AND status='SUCCEEDED'),
		(SELECT COUNT(*) FROM tickets WHERE booking_id=?)`, order.ID, order.ID).Scan(&successful, &tickets)
	if err != nil || successful != 1 || tickets != 1 {
		t.Fatalf("payments=%d tickets=%d err=%v", successful, tickets, err)
	}

	declined, _, err := app.reserve(ctx, user, "decline", holdRequest{EventID: event, SeatIDs: []int64{seats[1].ID}})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := app.requestPayment(ctx, user, declined.ID, "decline-"+user, "tok_fail"); err != nil {
		t.Fatal(err)
	}
	awaitState(t, ctx, app, declined.ID, "CANCELLED")

	expiring, _, err := app.reserve(ctx, user, "expiry", holdRequest{EventID: event, SeatIDs: []int64{seats[2].ID}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.ExecContext(ctx, "UPDATE bookings SET expires_at=UTC_TIMESTAMP(6)-INTERVAL 1 SECOND WHERE id=?", expiring.ID); err != nil {
		t.Fatal(err)
	}
	payResult := make(chan error, 1)
	go func() {
		_, _, err := app.requestPayment(ctx, user, expiring.ID, "expired-"+user, "tok_visa")
		payResult <- err
	}()
	if err := app.expire(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-payResult; !isFailure(err, 409) {
		t.Fatalf("expired hold payment: %v", err)
	}
	awaitState(t, ctx, app, expiring.ID, "EXPIRED")
	updated, err := app.readSeatMap(ctx, event)
	if err != nil || updated[0].Status != "BOOKED" || updated[1].Status != "AVAILABLE" || updated[2].Status != "AVAILABLE" {
		t.Fatalf("final seat ownership: %v, %v", updated, err)
	}
}

func awaitState(t *testing.T, parent context.Context, app *App, id int64, want string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(parent, 8*time.Second)
	defer cancel()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		var state string
		err := app.db.QueryRowContext(ctx, "SELECT status FROM bookings WHERE id=?", id).Scan(&state)
		if err != nil {
			t.Fatal(err)
		}
		if state == want {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("booking %d state=%s, want %s", id, state, want)
		case <-tick.C:
		}
	}
}

func TestMySQLPaymentReconciliation(t *testing.T) {
	app, ctx := integrationApp(t)
	app.cancel()
	app.workers.Wait()

	event, seats := testSeats(t, ctx, app)
	user := fmt.Sprintf("reconcile-%d", event)
	order, _, err := app.reserve(ctx, user, "hold", holdRequest{EventID: event, SeatIDs: []int64{seats[0].ID}})
	if err != nil {
		t.Fatal(err)
	}
	payment, _, err := app.requestPayment(ctx, user, order.ID, "reconcile-"+user, "tok_visa")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.ExecContext(ctx, "UPDATE outbox_events SET published_at=UTC_TIMESTAMP(6) WHERE aggregate_id=?", fmt.Sprint(order.ID)); err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.ExecContext(ctx, "UPDATE payments SET updated_at=UTC_TIMESTAMP(6)-INTERVAL 2 MINUTE WHERE id=?", payment.ID); err != nil {
		t.Fatal(err)
	}
	if err := app.reconcilePayments(ctx); err != nil {
		t.Fatal(err)
	}
	var queued int
	err = app.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM outbox_events WHERE aggregate_id=? AND published_at IS NULL", fmt.Sprint(order.ID)).Scan(&queued)
	if err != nil || queued != 1 {
		t.Fatalf("reconciliation should enqueue exactly once, got %d: %v", queued, err)
	}
	if _, err := app.db.ExecContext(ctx, "UPDATE bookings SET expires_at=UTC_TIMESTAMP(6)-INTERVAL 1 SECOND WHERE id=?", order.ID); err != nil {
		t.Fatal(err)
	}
	if err := app.expire(ctx); err != nil {
		t.Fatal(err)
	}
	awaitState(t, ctx, app, order.ID, "PAYMENT_PENDING")
	if _, err := app.db.ExecContext(ctx, `UPDATE payments SET created_at=UTC_TIMESTAMP(6)-INTERVAL 16 MINUTE,
		updated_at=UTC_TIMESTAMP(6)-INTERVAL 2 MINUTE WHERE id=?`, payment.ID); err != nil {
		t.Fatal(err)
	}
	if err := app.reconcilePayments(ctx); err != nil {
		t.Fatal(err)
	}
	awaitState(t, ctx, app, order.ID, "CANCELLED")
	latest, err := app.readSeatMap(ctx, event)
	if err != nil || latest[0].Status != "AVAILABLE" {
		t.Fatalf("reconciled booking should release its seat: %v, %v", latest, err)
	}
}
