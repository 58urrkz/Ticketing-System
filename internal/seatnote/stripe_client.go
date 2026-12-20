package seatnote

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	stripeCurrency = "inr"
	stripeAPI      = "https://api.stripe.com/v1/checkout/sessions"
	stripeVersion  = "2026-11-18.endive"
)

var stripeSessionID = regexp.MustCompile("^cs_test_[A-Za-z0-9]+$")

type stripeClient struct {
	key      string
	endpoint string
	http     *http.Client
}

type stripeSession struct {
	ID        string `json:"id"`
	URL       string `json:"url"`
	Reference string `json:"client_reference_id"`
	Currency  string `json:"currency"`
	Status    string `json:"status"`
	Payment   string `json:"payment_status"`
	Intent    string `json:"payment_intent"`
	Mode      string `json:"mode"`
	Amount    int64  `json:"amount_total"`
	Live      bool   `json:"livemode"`
}

func (s *stripeClient) create(ctx context.Context, reference, returnURL string, amount int64) (stripeSession, error) {
	form := url.Values{
		"mode":                                          {"payment"},
		"payment_method_types[0]":                       {"card"},
		"adaptive_pricing[enabled]":                     {"false"},
		"client_reference_id":                           {reference},
		"success_url":                                   {returnURL + "&stripe=success"},
		"cancel_url":                                    {returnURL + "&stripe=cancel"},
		"line_items[0][quantity]":                       {"1"},
		"line_items[0][price_data][currency]":           {stripeCurrency},
		"line_items[0][price_data][unit_amount]":        {strconv.FormatInt(amount, 10)},
		"line_items[0][price_data][product_data][name]": {"SeatNote tickets"},
	}
	return s.request(ctx, http.MethodPost, "", reference, form)
}

func (s *stripeClient) retrieve(ctx context.Context, id string) (stripeSession, error) {
	if !stripeSessionID.MatchString(id) {
		return stripeSession{}, errors.New("invalid Stripe test Session ID")
	}
	return s.request(ctx, http.MethodGet, "/"+id, "", nil)
}

func (s *stripeClient) expire(ctx context.Context, id string) (stripeSession, error) {
	if !stripeSessionID.MatchString(id) {
		return stripeSession{}, errors.New("invalid Stripe test Session ID")
	}
	return s.request(ctx, http.MethodPost, "/"+id+"/expire", "", nil)
}

func (s *stripeClient) request(ctx context.Context, method, path, key string, form url.Values) (stripeSession, error) {
	var result stripeSession
	req, err := http.NewRequestWithContext(ctx, method, s.endpoint+path, strings.NewReader(form.Encode()))
	if err != nil {
		return result, err
	}
	req.SetBasicAuth(s.key, "")
	req.Header.Set("Stripe-Version", stripeVersion)
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	res, err := s.http.Do(req)
	if err != nil {
		return result, err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return result, fmt.Errorf("Stripe Checkout API returned HTTP %d (request %q)", res.StatusCode, res.Header.Get("Request-Id"))
	}
	err = json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&result)
	return result, err
}

func validStripeSignature(payload []byte, header, secret string, now time.Time) bool {
	var timestamp string
	var signatures [][]byte
	for _, field := range strings.Split(header, ",") {
		key, value, _ := strings.Cut(strings.TrimSpace(field), "=")
		switch key {
		case "t":
			if timestamp != "" {
				return false
			}
			timestamp = value
		case "v1":
			if decoded, err := hex.DecodeString(value); err == nil {
				signatures = append(signatures, decoded)
			}
		}
	}
	seconds, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		return false
	}
	age := now.Sub(time.Unix(seconds, 0))
	if age < -5*time.Minute || age > 5*time.Minute {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestamp + "."))
	mac.Write(payload)
	expected := mac.Sum(nil)
	for _, signature := range signatures {
		if hmac.Equal(signature, expected) {
			return true
		}
	}
	return false
}
