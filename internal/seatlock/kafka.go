package seatlock

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strconv"
	"time"

	"github.com/segmentio/kafka-go"
)

const paymentTopic = "seatlock.payments.requested"

type kafkaPayments struct {
	writer *kafka.Writer
	reader *kafka.Reader
}

func startKafka(addresses []string) *kafkaPayments {
	return &kafkaPayments{
		writer: &kafka.Writer{Addr: kafka.TCP(addresses...), Balancer: &kafka.Hash{}, RequiredAcks: kafka.RequireAll,
			BatchTimeout: 20 * time.Millisecond, AllowAutoTopicCreation: true},
		reader: kafka.NewReader(kafka.ReaderConfig{Brokers: addresses, Topic: paymentTopic, GroupID: "seatlock-go-payment",
			MinBytes: 1, MaxBytes: 1 << 20, MaxWait: 500 * time.Millisecond}),
	}
}

func (a *App) relayKafka(ctx context.Context) error {
	items, err := a.pendingOutbox(ctx, 20)
	if err != nil {
		return err
	}
	for _, item := range items {
		data, err := json.Marshal(item.Request)
		if err != nil {
			return err
		}
		err = a.kafka.writer.WriteMessages(ctx, kafka.Message{
			Topic: paymentTopic,
			Key:   []byte(strconv.FormatInt(item.Request.BookingID, 10)),
			Value: data,
			Headers: []kafka.Header{{Key: "eventId", Value: []byte(strconv.FormatInt(item.ID, 10))},
				{Key: "eventType", Value: []byte("PaymentRequested")}},
		})
		if err != nil {
			return err
		}
		if _, err := a.db.ExecContext(ctx, `UPDATE outbox_events SET published_at=UTC_TIMESTAMP(6),last_error=NULL
			WHERE id=? AND published_at IS NULL`, item.ID); err != nil {
			return err
		}
	}
	return nil
}

func (a *App) consumeKafka(ctx context.Context) {
	defer a.workers.Done()
	defer a.kafka.reader.Close()
	for ctx.Err() == nil {
		message, err := a.kafka.reader.FetchMessage(ctx)
		if err != nil {
			if !retryKafka(ctx, err) {
				return
			}
			continue
		}
		applied := false
		for attempt := 0; attempt < 4; attempt++ {
			if err = a.applyKafkaMessage(ctx, message); err == nil {
				applied = true
				break
			}
			if !retryKafka(ctx, err) {
				return
			}
		}
		if !applied {
			dead := kafka.Message{Topic: paymentTopic + "-dlt", Key: message.Key, Value: message.Value, Headers: message.Headers}
			for {
				err = a.kafka.writer.WriteMessages(ctx, dead)
				if err == nil {
					break
				}
				if !retryKafka(ctx, err) {
					return
				}
			}
		}
		for {
			err = a.kafka.reader.CommitMessages(ctx, message)
			if err == nil {
				break
			}
			if !retryKafka(ctx, err) {
				return
			}
		}
	}
}

func (a *App) applyKafkaMessage(ctx context.Context, message kafka.Message) error {
	var id int64
	for _, h := range message.Headers {
		if h.Key == "eventId" {
			id, _ = strconv.ParseInt(string(h.Value), 10, 64)
			break
		}
	}
	var req paymentRequest
	if err := json.Unmarshal(message.Value, &req); err != nil {
		return err
	}
	if id < 1 || req.BookingID < 1 || req.PaymentID < 1 {
		return errors.New("invalid Kafka payment event")
	}
	job, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return a.completePayment(job, outboxItem{ID: id, Request: req})
}

func retryKafka(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	log.Printf("SeatLock Kafka retry: %v", err)
	wait := time.NewTimer(time.Second)
	defer wait.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-wait.C:
		return true
	}
}

func (a *App) reconcilePayments(ctx context.Context) error {
	rows, err := a.db.QueryContext(ctx, `SELECT p.id,p.booking_id FROM payments p
		WHERE p.status='PENDING' AND p.updated_at < UTC_TIMESTAMP(6)-INTERVAL 1 MINUTE
		AND NOT EXISTS (SELECT 1 FROM stripe_checkouts s WHERE s.payment_id=p.id) ORDER BY p.created_at,p.id LIMIT 20`)
	if err != nil {
		return err
	}
	var pending []paymentRequest
	for rows.Next() {
		var req paymentRequest
		if err := rows.Scan(&req.PaymentID, &req.BookingID); err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, req)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, req := range pending {
		if err := a.reconcilePayment(ctx, req); err != nil {
			return err
		}
	}
	return nil
}

func (a *App) reconcilePayment(ctx context.Context, req paymentRequest) error {
	var releasedEvent int64
	err := transact(ctx, a.db, func(tx *sql.Tx) error {
		b, err := scanBooking(tx.QueryRowContext(ctx, "SELECT "+bookingColumns+" FROM bookings WHERE id=? FOR UPDATE", req.BookingID))
		if err != nil {
			return err
		}
		var status string
		var created, updated time.Time
		if err := tx.QueryRowContext(ctx, "SELECT status,created_at,updated_at FROM payments WHERE id=? AND booking_id=? FOR UPDATE", req.PaymentID, b.ID).
			Scan(&status, &created, &updated); err != nil {
			return err
		}
		if status != "PENDING" || b.Status != "PAYMENT_PENDING" || time.Since(updated) < time.Minute {
			return nil
		}
		if time.Since(created) >= 15*time.Minute {
			if _, err := tx.ExecContext(ctx, `UPDATE payments SET status='FAILED',failure_reason='Payment provider unavailable',updated_at=UTC_TIMESTAMP(6) WHERE id=?`, req.PaymentID); err != nil {
				return err
			}
			if err := release(ctx, tx, b, "CANCELLED"); err != nil {
				return err
			}
			releasedEvent = b.EventID
			return nil
		}
		var queued bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM outbox_events WHERE aggregate_id=?
			AND event_type='PaymentRequested' AND published_at IS NULL)`, fmt.Sprint(b.ID)).Scan(&queued)
		if err != nil {
			return err
		}
		if !queued {
			if err := enqueuePayment(ctx, tx, req); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, "UPDATE payments SET updated_at=UTC_TIMESTAMP(6) WHERE id=?", req.PaymentID)
		return err
	})
	if err == nil && releasedEvent != 0 {
		a.seatsChanged(releasedEvent)
	}
	return err
}
