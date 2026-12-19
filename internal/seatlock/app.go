package seatlock

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/go-sql-driver/mysql"
	"github.com/redis/go-redis/v9"
	"golang.org/x/crypto/bcrypt"
)

//go:embed schema.sql
var schema string

type Config struct {
	Listen, DSN, RedisAddr, RedisPassword, RedisURL, JWTSecret string
	LockingStrategy                                            string
	KafkaBrokers                                               []string
	AdminEmail, AdminPassword                                  string
	StripeKey, StripeWebhookSecret, StripeReturnOrigin         string
	Demo, RateLimit                                            bool
	HoldTTL                                                    time.Duration
	stripeTransport                                            http.RoundTripper
}

func ConfigFromEnv() Config {
	brokers := strings.FieldsFunc(os.Getenv("KAFKA_BROKERS"), func(r rune) bool { return r == ',' || r == ' ' })
	return Config{
		Listen:              env("LISTEN_ADDR", "127.0.0.1:8082"),
		DSN:                 env("MYSQL_DSN", "seatlock:123456@tcp(127.0.0.1:13306)/seatlock"),
		RedisAddr:           env("REDIS_ADDR", "127.0.0.1:16380"),
		RedisPassword:       os.Getenv("REDIS_PASSWORD"),
		RedisURL:            os.Getenv("REDIS_URL"),
		JWTSecret:           os.Getenv("JWT_SECRET"),
		LockingStrategy:     strings.ToUpper(env("LOCKING_STRATEGY", "PESSIMISTIC")),
		KafkaBrokers:        brokers,
		AdminEmail:          os.Getenv("ADMIN_EMAIL"),
		AdminPassword:       os.Getenv("ADMIN_PASSWORD"),
		StripeKey:           os.Getenv("STRIPE_TEST_SECRET_KEY"),
		StripeWebhookSecret: os.Getenv("STRIPE_WEBHOOK_SECRET"),
		StripeReturnOrigin:  os.Getenv("STRIPE_RETURN_ORIGIN"),
		Demo:                env("DEMO_SEED", "true") == "true",
		RateLimit:           env("RATE_LIMIT", "true") == "true",
		HoldTTL:             10 * time.Minute,
	}
}

func env(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

type App struct {
	config    Config
	db        *sql.DB
	redis     *redis.Client
	key       [32]byte
	dummyHash []byte
	static    fs.FS
	cancel    context.CancelFunc
	workers   sync.WaitGroup
	kafka     *kafkaPayments
	stripe    *stripeClient
}

func Open(parent context.Context, cfg Config, static fs.FS) (*App, error) {
	stripe, err := newStripeClient(&cfg)
	if err != nil {
		return nil, err
	}
	if cfg.HoldTTL <= 0 {
		return nil, errors.New("hold TTL must be positive")
	}
	if cfg.LockingStrategy != "PESSIMISTIC" && cfg.LockingStrategy != "OPTIMISTIC" && cfg.LockingStrategy != "REDIS" {
		return nil, errors.New("LOCKING_STRATEGY must be PESSIMISTIC, OPTIMISTIC or REDIS")
	}
	dsn, err := mysql.ParseDSN(cfg.DSN)
	if err != nil {
		return nil, fmt.Errorf("invalid MySQL DSN: %w", err)
	}
	dsn.ParseTime, dsn.Loc = true, time.UTC
	if dsn.Params == nil {
		dsn.Params = make(map[string]string)
	}
	dsn.Params["time_zone"] = "'+00:00'"
	redisOptions := &redis.Options{Addr: cfg.RedisAddr, Password: cfg.RedisPassword}
	if cfg.RedisURL != "" {
		redisOptions, err = redis.ParseURL(cfg.RedisURL)
		if err != nil {
			return nil, errors.New("invalid REDIS_URL")
		}
	}
	db, err := sql.Open("mysql", dsn.FormatDSN())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(30)
	db.SetMaxIdleConns(10)
	db.SetConnMaxLifetime(5 * time.Minute)
	cache := redis.NewClient(redisOptions)
	ctx, cancel := context.WithCancel(parent)
	app := &App{config: cfg, db: db, redis: cache, static: static, cancel: cancel, stripe: stripe}
	if err := app.initialize(ctx); err != nil {
		app.Close()
		return nil, err
	}
	return app, nil
}

func (a *App) initialize(ctx context.Context) error {
	if err := a.db.PingContext(ctx); err != nil {
		return fmt.Errorf("connect to MySQL: %w", err)
	}
	if err := a.redis.Ping(ctx).Err(); err != nil {
		return fmt.Errorf("connect to Redis: %w", err)
	}
	if err := a.migrate(ctx); err != nil {
		return fmt.Errorf("migrate MySQL: %w", err)
	}
	if a.config.JWTSecret != "" {
		a.key = sha256.Sum256([]byte(a.config.JWTSecret))
	} else if _, err := rand.Read(a.key[:]); err != nil {
		return err
	}
	dummy, err := randomString(24)
	if err != nil {
		return err
	}
	a.dummyHash, err = bcrypt.GenerateFromPassword([]byte(dummy), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	if err := a.bootstrapAdmin(ctx); err != nil {
		return err
	}
	if a.config.Demo {
		if err := a.seed(ctx); err != nil {
			return fmt.Errorf("seed demo: %w", err)
		}
	}
	a.background(ctx, 5*time.Second, a.expire)
	if len(a.config.KafkaBrokers) == 0 {
		a.background(ctx, 200*time.Millisecond, a.dispatch)
	} else {
		a.kafka = startKafka(a.config.KafkaBrokers)
		a.background(ctx, 200*time.Millisecond, a.relayKafka)
		a.workers.Add(1)
		go a.consumeKafka(ctx)
	}
	a.background(ctx, 30*time.Second, a.reconcilePayments)
	if a.stripe != nil {
		a.background(ctx, 15*time.Second, a.reconcileStripe)
	}
	a.background(ctx, time.Second, a.admitWaiting)
	return nil
}

func (a *App) migrate(ctx context.Context) error {
	conn, err := a.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	var locked sql.NullInt64
	if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK(CONCAT(DATABASE(), ':seatlock-schema'), 15)").Scan(&locked); err != nil {
		return err
	}
	if !locked.Valid || locked.Int64 != 1 {
		return errors.New("could not lock schema migration")
	}
	defer conn.ExecContext(context.Background(), "SELECT RELEASE_LOCK(CONCAT(DATABASE(), ':seatlock-schema'))")
	for _, stmt := range strings.Split(schema, ";") {
		if strings.TrimSpace(stmt) != "" {
			if _, err := conn.ExecContext(ctx, stmt); err != nil {
				return err
			}
		}
	}
	return nil
}

func (a *App) background(ctx context.Context, delay time.Duration, run func(context.Context) error) {
	a.workers.Add(1)
	go func() {
		defer a.workers.Done()
		ticker := time.NewTicker(delay)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				job, cancel := context.WithTimeout(ctx, 8*time.Second)
				err := run(job)
				cancel()
				if err != nil && ctx.Err() == nil {
					log.Printf("SeatLock background job: %v", err)
				}
			}
		}
	}()
}

func (a *App) Close() {
	a.cancel()
	a.workers.Wait()
	if a.kafka != nil {
		a.kafka.writer.Close()
	}
	a.redis.Close()
	a.db.Close()
}

func (a *App) Address() string { return a.config.Listen }

func (a *App) Handler() http.Handler {
	router := gin.New()
	router.Use(gin.Recovery())
	_ = router.SetTrustedProxies(nil)

	api := router.Group("/api")
	api.GET("/events", a.events)
	api.GET("/events/:eventId", a.event)
	api.GET("/events/:eventId/seats", a.seats)
	api.GET("/events/:eventId/seats/stream", a.stream)
	api.GET("/events/:eventId/stats", a.stats)
	api.POST("/auth/register", a.authLimit, a.register)
	api.POST("/auth/login", a.authLimit, a.login)
	api.POST("/auth/guest", a.guest)
	api.GET("/payment-options", a.paymentOptions)
	api.POST("/webhooks/stripe", a.stripeWebhook)

	user := api.Group("", a.authenticate)
	user.GET("/auth/me", a.me)
	user.POST("/events", a.admin, a.createEvent)
	user.GET("/events/:eventId/queue", a.queueStatus)
	user.POST("/events/:eventId/queue", a.joinQueue)
	user.POST("/bookings", a.bookingLimit, a.hold)
	user.GET("/bookings", a.bookings)
	user.GET("/bookings/:bookingId", a.booking)
	user.DELETE("/bookings/:bookingId", a.cancelBooking)
	user.POST("/bookings/:bookingId/payments", a.pay)
	user.GET("/bookings/:bookingId/payment", a.bookingPayment)
	user.GET("/payments/:paymentId", a.payment)
	user.GET("/notifications", a.notifications)
	user.GET("/tickets", a.tickets)
	user.GET("/tickets/:ticketId/qr.png", a.ticketPNG)
	user.POST("/tickets/check-in", a.admin, a.checkIn)
	user.POST("/tickets/check-in/scan", a.admin, a.scanTicket)
	router.GET("/actuator/health", a.health)

	files := http.FileServer(http.FS(a.static))
	router.NoRoute(func(c *gin.Context) {
		if c.Request.Method != http.MethodGet && c.Request.Method != http.MethodHead {
			problem(c, 404, "Not found")
			return
		}
		files.ServeHTTP(c.Writer, c.Request)
	})
	return router
}

func (a *App) health(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), time.Second)
	defer cancel()
	state, code := "UP", 200
	db, cache := "UP", "UP"
	if a.db.PingContext(ctx) != nil {
		db, state, code = "DOWN", "DOWN", 503
	}
	if a.redis.Ping(ctx).Err() != nil {
		cache, state, code = "DOWN", "DOWN", 503
	}
	c.JSON(code, gin.H{"status": state, "components": gin.H{
		"db": gin.H{"status": db}, "redis": gin.H{"status": cache},
	}})
}

type failure struct {
	status int
	detail string
}

func (f failure) Error() string { return f.detail }

func problem(c *gin.Context, status int, detail string) {
	writeProblem(c, status, detail, nil)
}

func writeProblem(c *gin.Context, status int, detail string, seatIDs []int64) {
	c.Header("Content-Type", "application/problem+json")
	body := gin.H{
		"type": "about:blank", "title": http.StatusText(status), "status": status,
		"detail": detail, "instance": c.Request.URL.Path,
	}
	if len(seatIDs) > 0 {
		body["seatIds"] = seatIDs
	}
	c.AbortWithStatusJSON(status, body)
}

func respondError(c *gin.Context, err error) {
	var f failure
	var seats seatConflict
	switch {
	case errors.As(err, &seats):
		writeProblem(c, 409, seats.Error(), seats.ids)
	case errors.As(err, &f):
		problem(c, f.status, f.detail)
	case errors.Is(err, sql.ErrNoRows):
		problem(c, 404, "Resource not found")
	default:
		log.Printf("%s: %v", c.FullPath(), err)
		problem(c, 500, "An unexpected error occurred")
	}
}

func positiveID(c *gin.Context, key string) (int64, bool) {
	id, err := strconv.ParseInt(c.Param(key), 10, 64)
	if err != nil || id < 1 {
		problem(c, 400, "Invalid "+key)
		return 0, false
	}
	return id, true
}

func duplicate(err error) bool {
	var dbErr *mysql.MySQLError
	return errors.As(err, &dbErr) && dbErr.Number == 1062
}

func transact(ctx context.Context, db *sql.DB, fn func(*sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

type queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type scanner interface{ Scan(...any) error }

func parseBody(c *gin.Context, body any) bool {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20)
	if err := c.ShouldBindJSON(body); err != nil {
		problem(c, 400, "Invalid request body")
		return false
	}
	return true
}
