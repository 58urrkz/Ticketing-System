package seatnote

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/mail"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/crypto/bcrypt"
)

type userView struct {
	ID    string   `json:"id"`
	Name  string   `json:"name"`
	Email *string  `json:"email"`
	Roles []string `json:"roles"`
	Guest bool     `json:"guest"`
}

type claims struct {
	jwt.RegisteredClaims
	Name  string   `json:"name"`
	Email *string  `json:"email,omitempty"`
	Roles []string `json:"roles"`
}

type authRequest struct {
	Name     string `json:"name"`
	Email    string `json:"email"`
	Password string `json:"password"`
}

func randomString(size int) (string, error) {
	buf := make([]byte, size)
	_, err := rand.Read(buf)
	return hex.EncodeToString(buf), err
}

func normalizedEmail(email string) string { return strings.ToLower(strings.TrimSpace(email)) }

func validEmail(email string) bool {
	address, err := mail.ParseAddress(email)
	return err == nil && address.Address == email && len(email) <= 254
}

func account(id int64, name, email, role string) userView {
	roles := []string{"USER"}
	if role == "ADMIN" {
		roles = append(roles, "ADMIN")
	}
	return userView{ID: "user-" + strconv.FormatInt(id, 10), Name: name, Email: &email, Roles: roles}
}

func (a *App) issue(c *gin.Context, user userView, status int) {
	now := time.Now().UTC().Truncate(time.Second)
	expires := now.Add(7 * 24 * time.Hour)
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims{
		RegisteredClaims: jwt.RegisteredClaims{Issuer: "seatlock", Subject: user.ID,
			IssuedAt: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(expires)},
		Name: user.Name, Email: user.Email, Roles: user.Roles,
	}).SignedString(a.key[:])
	if err != nil {
		respondError(c, err)
		return
	}
	c.JSON(status, gin.H{"token": token, "expiresAt": expires, "user": user})
}

func (a *App) register(c *gin.Context) {
	var req authRequest
	if !parseBody(c, &req) {
		return
	}
	req.Email, req.Name = normalizedEmail(req.Email), strings.TrimSpace(req.Name)
	if !validEmail(req.Email) || req.Name == "" || utf8.RuneCountInString(req.Name) > 100 || len(req.Password) < 8 || len(req.Password) > 72 || strings.TrimSpace(req.Password) == "" {
		problem(c, 400, "Please check your name, email and password")
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
	if err != nil {
		respondError(c, err)
		return
	}
	result, err := a.db.ExecContext(c.Request.Context(),
		"INSERT INTO users(email,name,password_hash) VALUES(?,?,?)", req.Email, req.Name, hash)
	if duplicate(err) {
		problem(c, 409, "An account with this email already exists")
		return
	}
	if err != nil {
		respondError(c, err)
		return
	}
	id, err := result.LastInsertId()
	if err != nil {
		respondError(c, err)
		return
	}
	a.issue(c, account(id, req.Name, req.Email, "USER"), 201)
}

func (a *App) login(c *gin.Context) {
	var req authRequest
	if !parseBody(c, &req) {
		return
	}
	req.Email = normalizedEmail(req.Email)
	if req.Email == "" || strings.TrimSpace(req.Password) == "" {
		problem(c, 400, "Please enter your email and password")
		return
	}
	var id int64
	var name, role string
	hash := a.dummyHash
	err := a.db.QueryRowContext(c.Request.Context(), "SELECT id,name,role,password_hash FROM users WHERE email=?", req.Email).
		Scan(&id, &name, &role, &hash)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		respondError(c, err)
		return
	}
	if bcrypt.CompareHashAndPassword(hash, []byte(req.Password)) != nil || id == 0 {
		problem(c, 401, "Wrong email or password")
		return
	}
	a.issue(c, account(id, name, req.Email, role), 200)
}

func (a *App) guest(c *gin.Context) {
	id, err := randomString(8)
	if err != nil {
		respondError(c, err)
		return
	}
	a.issue(c, userView{ID: "guest-" + id, Name: "Guest", Roles: []string{"GUEST"}, Guest: true}, 200)
}

func (a *App) authenticate(c *gin.Context) {
	scheme, token, ok := strings.Cut(c.GetHeader("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		problem(c, 401, "Authentication required")
		return
	}
	var cl claims
	parsed, err := jwt.ParseWithClaims(token, &cl, func(*jwt.Token) (any, error) { return a.key[:], nil },
		jwt.WithValidMethods([]string{"HS256"}), jwt.WithIssuer("seatlock"), jwt.WithExpirationRequired())
	if err != nil || !parsed.Valid || cl.Subject == "" {
		problem(c, 401, "Invalid or expired token")
		return
	}
	c.Set("user", userView{ID: cl.Subject, Name: cl.Name, Email: cl.Email, Roles: cl.Roles,
		Guest: strings.HasPrefix(cl.Subject, "guest-")})
	c.Next()
}

func caller(c *gin.Context) userView { return c.MustGet("user").(userView) }

func (a *App) admin(c *gin.Context) {
	for _, role := range caller(c).Roles {
		if role == "ADMIN" {
			c.Next()
			return
		}
	}
	problem(c, 403, "Organizer access required")
}

func (a *App) me(c *gin.Context) { c.JSON(200, caller(c)) }

func (a *App) bootstrapAdmin(ctx context.Context) error {
	email := normalizedEmail(a.config.AdminEmail)
	if email == "" && a.config.AdminPassword == "" {
		return nil
	}
	if !validEmail(email) || len(a.config.AdminPassword) < 8 || len(a.config.AdminPassword) > 72 {
		return errors.New("valid ADMIN_EMAIL and an ADMIN_PASSWORD of 8 to 72 bytes are required")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(a.config.AdminPassword), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	_, err = a.db.ExecContext(ctx, `INSERT INTO users(email,name,password_hash,role)
		VALUES(?,'Organizer',?,'ADMIN') ON DUPLICATE KEY UPDATE role='ADMIN',password_hash=?`, email, hash, hash)
	return err
}
