package seatlock

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

type eventView struct {
	ID           int64     `json:"id"`
	Name         string    `json:"name"`
	Venue        string    `json:"venue"`
	StartsAt     time.Time `json:"startsAt"`
	CreatedAt    time.Time `json:"createdAt"`
	QueueEnabled bool      `json:"queueEnabled"`
	Category     string    `json:"category"`
	Total        *int64    `json:"totalSeats"`
	Available    *int64    `json:"availableSeats"`
	MinPrice     *int64    `json:"minPriceCents"`
	MaxPrice     *int64    `json:"maxPriceCents"`
}

type seatView struct {
	ID      int64  `json:"id"`
	Section string `json:"section"`
	Row     string `json:"rowLabel"`
	Number  int    `json:"seatNumber"`
	Price   int64  `json:"priceCents"`
	Status  string `json:"status"`
}

type sectionRequest struct {
	Name        string `json:"name"`
	Rows        int    `json:"rows"`
	SeatsPerRow int    `json:"seatsPerRow"`
	Price       int64  `json:"priceCents"`
}

type eventRequest struct {
	Name         string           `json:"name"`
	Venue        string           `json:"venue"`
	StartsAt     time.Time        `json:"startsAt"`
	Sections     []sectionRequest `json:"sections"`
	QueueEnabled bool             `json:"queueEnabled"`
	Category     string           `json:"category"`
}

const eventColumns = "e.id,e.name,e.venue,e.starts_at,e.created_at,e.queue_enabled,e.category"

func eventFields(e *eventView) []any {
	return []any{&e.ID, &e.Name, &e.Venue, &e.StartsAt, &e.CreatedAt, &e.QueueEnabled, &e.Category}
}

func (a *App) findEvent(ctx context.Context, id int64) (eventView, error) {
	var e eventView
	err := a.db.QueryRowContext(ctx, "SELECT "+eventColumns+" FROM events e WHERE e.id=?", id).Scan(eventFields(&e)...)
	return e, err
}

func (a *App) events(c *gin.Context) {
	rows, err := a.db.QueryContext(c.Request.Context(), `SELECT `+eventColumns+`,
		COALESCE(s.total,0),COALESCE(s.free_count,0),COALESCE(s.min_price,0),COALESCE(s.max_price,0)
		FROM events e LEFT JOIN (
			SELECT event_id,COUNT(*) AS total,SUM(status='AVAILABLE') AS free_count,
				MIN(price_cents) AS min_price,MAX(price_cents) AS max_price
			FROM seats GROUP BY event_id
		) s ON s.event_id=e.id ORDER BY e.starts_at,e.id`)
	if err != nil {
		respondError(c, err)
		return
	}
	defer rows.Close()
	result := make([]eventView, 0)
	for rows.Next() {
		var e eventView
		if err := rows.Scan(append(eventFields(&e), &e.Total, &e.Available, &e.MinPrice, &e.MaxPrice)...); err != nil {
			respondError(c, err)
			return
		}
		result = append(result, e)
	}
	if err := rows.Err(); err != nil {
		respondError(c, err)
		return
	}
	c.JSON(200, result)
}

func (a *App) event(c *gin.Context) {
	id, ok := positiveID(c, "eventId")
	if !ok {
		return
	}
	event, err := a.findEvent(c.Request.Context(), id)
	if err != nil {
		respondError(c, err)
		return
	}
	c.JSON(200, event)
}

func (a *App) createEvent(c *gin.Context) {
	var req eventRequest
	if !parseBody(c, &req) {
		return
	}
	id, err := a.insertEvent(c.Request.Context(), req)
	if err != nil {
		respondError(c, err)
		return
	}
	event, err := a.findEvent(c.Request.Context(), id)
	if err != nil {
		respondError(c, err)
		return
	}
	c.Header("Location", fmt.Sprintf("/api/events/%d", id))
	c.JSON(201, event)
}

func (a *App) insertEvent(ctx context.Context, req eventRequest) (id int64, err error) {
	req.Name, req.Venue = strings.TrimSpace(req.Name), strings.TrimSpace(req.Venue)
	if req.Name == "" || req.Venue == "" || utf8.RuneCountInString(req.Name) > 200 ||
		utf8.RuneCountInString(req.Venue) > 200 || !req.StartsAt.After(time.Now()) || len(req.Sections) < 1 || len(req.Sections) > 20 {
		return 0, failure{400, "An event requires a name, venue, future start time, and sections"}
	}
	if req.Category == "" {
		req.Category = "OTHER"
	}
	switch req.Category {
	case "CONCERT", "COMEDY", "SPORTS", "THEATRE", "OTHER":
	default:
		return 0, failure{400, "Unknown event category"}
	}
	sections := make(map[string]bool)
	for i, s := range req.Sections {
		s.Name = strings.TrimSpace(s.Name)
		if s.Name == "" || utf8.RuneCountInString(s.Name) > 50 || sections[s.Name] || s.Rows < 1 || s.Rows > 26 ||
			s.SeatsPerRow < 1 || s.SeatsPerRow > 100 || s.Price < 0 || s.Price > 1<<59 {
			return 0, failure{400, "Invalid or duplicate seating section"}
		}
		sections[s.Name] = true
		req.Sections[i] = s
	}
	err = transact(ctx, a.db, func(tx *sql.Tx) error {
		row, err := tx.ExecContext(ctx, "INSERT INTO events(name,venue,starts_at,queue_enabled,category) VALUES(?,?,?,?,?)",
			req.Name, req.Venue, req.StartsAt.UTC(), req.QueueEnabled, req.Category)
		if err != nil {
			return err
		}
		id, err = row.LastInsertId()
		if err != nil {
			return err
		}
		stmt, err := tx.PrepareContext(ctx, "INSERT INTO seats(event_id,section,row_label,seat_number,price_cents) VALUES(?,?,?,?,?)")
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, s := range req.Sections {
			for row := 0; row < s.Rows; row++ {
				for col := 1; col <= s.SeatsPerRow; col++ {
					if _, err := stmt.ExecContext(ctx, id, s.Name, string(rune('A'+row)), col, s.Price); err != nil {
						return err
					}
				}
			}
		}
		return nil
	})
	return id, err
}

const seatColumns = "s.id,s.section,s.row_label,s.seat_number,s.price_cents,s.status"

func readSeats(ctx context.Context, q queryer, statement string, args ...any) ([]seatView, error) {
	rows, err := q.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]seatView, 0)
	for rows.Next() {
		var s seatView
		if err := rows.Scan(&s.ID, &s.Section, &s.Row, &s.Number, &s.Price, &s.Status); err != nil {
			return nil, err
		}
		items = append(items, s)
	}
	return items, rows.Err()
}

func (a *App) readSeatMap(ctx context.Context, id int64) ([]seatView, error) {
	return readSeats(ctx, a.db, "SELECT "+seatColumns+" FROM seats s WHERE s.event_id=? ORDER BY s.section,s.row_label,s.seat_number", id)
}

func cacheKey(eventID int64) string  { return fmt.Sprintf("seatlock:go:seatmap:%d", eventID) }
func seatTopic(eventID int64) string { return fmt.Sprintf("seatlock:go:seat-changes:%d", eventID) }

func (a *App) seatsChanged(eventID int64) {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	_, _ = a.redis.Pipelined(ctx, func(pipe redis.Pipeliner) error {
		pipe.Del(ctx, cacheKey(eventID))
		pipe.Publish(ctx, seatTopic(eventID), "changed")
		return nil
	})
}

func (a *App) seats(c *gin.Context) {
	id, ok := positiveID(c, "eventId")
	if !ok {
		return
	}
	ctx := c.Request.Context()
	if _, err := a.findEvent(ctx, id); err != nil {
		respondError(c, err)
		return
	}
	status := c.Query("status")
	if status != "" && status != "AVAILABLE" && status != "HELD" && status != "BOOKED" {
		problem(c, 400, "Invalid seat status")
		return
	}
	var items []seatView
	fromCache := "MISS"
	if raw, err := a.redis.Get(ctx, cacheKey(id)).Bytes(); err == nil && json.Unmarshal(raw, &items) == nil {
		fromCache = "HIT"
	} else {
		var err error
		items, err = a.readSeatMap(ctx, id)
		if err != nil {
			respondError(c, err)
			return
		}
		if raw, err := json.Marshal(items); err == nil {
			_ = a.redis.Set(ctx, cacheKey(id), raw, 5*time.Second).Err()
		}
	}
	if status != "" {
		filtered := make([]seatView, 0)
		for _, s := range items {
			if s.Status == status {
				filtered = append(filtered, s)
			}
		}
		items = filtered
	}
	c.Header("X-Cache", fromCache)
	c.JSON(200, items)
}

func (a *App) stream(c *gin.Context) {
	id, ok := positiveID(c, "eventId")
	if !ok {
		return
	}
	ctx := c.Request.Context()
	if _, err := a.findEvent(ctx, id); err != nil {
		respondError(c, err)
		return
	}
	sub := a.redis.Subscribe(ctx, seatTopic(id))
	defer sub.Close()
	changes := sub.Channel()
	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("X-Accel-Buffering", "no")
	type state struct {
		ID     int64  `json:"id"`
		Status string `json:"status"`
	}
	var last string
	send := func() bool {
		seats, err := a.readSeatMap(ctx, id)
		if err != nil {
			return false
		}
		states := make([]state, 0, len(seats))
		for _, s := range seats {
			states = append(states, state{s.ID, s.Status})
		}
		payload, _ := json.Marshal(states)
		if string(payload) != last {
			c.SSEvent("seats", string(payload))
			c.Writer.Flush()
			last = string(payload)
		}
		return true
	}
	if !send() {
		problem(c, http.StatusServiceUnavailable, "Seat stream unavailable")
		return
	}
	poll := time.NewTicker(5 * time.Second)
	defer poll.Stop()
	heartbeat := time.NewTicker(20 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-changes:
			if !ok {
				changes = nil
			}
			if !send() {
				return
			}
		case <-poll.C:
			if !send() {
				return
			}
		case <-heartbeat.C:
			if _, err := c.Writer.WriteString(": heartbeat\n\n"); err != nil {
				return
			}
			c.Writer.Flush()
		}
	}
}

func (a *App) stats(c *gin.Context) {
	id, ok := positiveID(c, "eventId")
	if !ok {
		return
	}
	ctx := c.Request.Context()
	if _, err := a.findEvent(ctx, id); err != nil {
		respondError(c, err)
		return
	}
	seats, err := countByStatus(ctx, a.db, "SELECT status, COUNT(*) FROM seats WHERE event_id=? GROUP BY status", id)
	if err != nil {
		respondError(c, err)
		return
	}
	bookings, err := countByStatus(ctx, a.db, "SELECT status, COUNT(*) FROM bookings WHERE event_id=? GROUP BY status", id)
	if err != nil {
		respondError(c, err)
		return
	}
	var overlap int64
	err = a.db.QueryRowContext(ctx, `SELECT COUNT(DISTINCT a.seat_id) FROM booking_seats a
		JOIN booking_seats b ON b.seat_id=a.seat_id AND b.booking_id>a.booking_id
		JOIN bookings ba ON ba.id=a.booking_id JOIN bookings bb ON bb.id=b.booking_id
		WHERE ba.event_id=? AND bb.event_id=? AND
		(bb.status NOT IN ('CANCELLED','EXPIRED') OR ba.created_at < bb.updated_at) AND
		(ba.status NOT IN ('CANCELLED','EXPIRED') OR bb.created_at < ba.updated_at)`, id, id).Scan(&overlap)
	if err != nil {
		respondError(c, err)
		return
	}
	var total int64
	for _, count := range seats {
		total += count
	}
	c.JSON(200, gin.H{"eventId": id, "totalSeats": total, "seatsByStatus": seats, "bookingsByStatus": bookings, "doubleBookedSeats": overlap})
}

func countByStatus(ctx context.Context, q queryer, statement string, id int64) (map[string]int64, error) {
	rows, err := q.QueryContext(ctx, statement, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[string]int64)
	for rows.Next() {
		var status string
		var count int64
		if err := rows.Scan(&status, &count); err != nil {
			return nil, err
		}
		result[status] = count
	}
	return result, rows.Err()
}

func (a *App) seed(ctx context.Context) error {
	india := time.FixedZone("Asia/Kolkata", 19800)
	now := time.Now().In(india)
	for _, item := range []struct {
		name, venue, category string
		days, hour            int
		sections              []sectionRequest
	}{
		{"Neon Nights: Indie Music Festival", "Riverside Arena, Mumbai", "CONCERT", 12, 19, []sectionRequest{{"VIP", 2, 10, 499900}, {"GOLD", 4, 14, 249900}, {"SILVER", 4, 16, 129900}}},
		{"The Laugh Riot: Stand-up Special", "The Comedy Loft, Bengaluru", "COMEDY", 6, 20, []sectionRequest{{"FRONT ROW", 1, 12, 149900}, {"PREMIUM", 3, 14, 99900}, {"STANDARD", 4, 14, 59900}}},
		{"City Derby: Football Finals", "Central Stadium, Chennai", "SPORTS", 18, 18, []sectionRequest{{"PAVILION", 3, 16, 349900}, {"EAST STAND", 5, 18, 119900}, {"WEST STAND", 5, 18, 99900}}},
		{"Romeo & Juliet: A Modern Retelling", "Grand Playhouse, New Delhi", "THEATRE", 9, 19, []sectionRequest{{"ORCHESTRA", 4, 12, 189900}, {"MEZZANINE", 3, 14, 109900}, {"BALCONY", 3, 14, 69900}}},
		{"Symphony Under the Stars", "Lakeside Amphitheatre, Pune", "CONCERT", 24, 18, []sectionRequest{{"PLATINUM", 2, 12, 299900}, {"LAWN", 5, 16, 89900}}},
	} {
		var present bool
		err := a.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events e JOIN seats s ON s.event_id=e.id
			WHERE e.name=? AND e.starts_at>? AND s.status='AVAILABLE')`, item.name, now.UTC()).Scan(&present)
		if err != nil {
			return err
		}
		if !present {
			start := time.Date(now.Year(), now.Month(), now.Day()+item.days, item.hour, 0, 0, 0, india)
			if _, err := a.insertEvent(ctx, eventRequest{Name: item.name, Venue: item.venue, Category: item.category, StartsAt: start, Sections: item.sections}); err != nil {
				return err
			}
		}
	}
	return nil
}
