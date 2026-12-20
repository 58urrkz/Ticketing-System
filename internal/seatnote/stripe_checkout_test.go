package seatnote

import "testing"

func TestStripeCheckoutKeyMode(t *testing.T) {
	for _, test := range []struct {
		name string
		key  string
		want bool
	}{
		{"test secret", "sk_test_local", true},
		{"restricted test secret", "rk_test_local", true},
		{"temporary sandbox", "rkcs_test_local", true},
		{"live secret", "sk_live_local", false},
		{"restricted live secret", "rk_live_local", false},
		{"publishable key", "pk_test_local", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := Config{
				StripeKey:           test.key,
				StripeWebhookSecret: "whsec_local",
				StripeReturnOrigin:  "http://127.0.0.1:8082",
			}
			client, err := newStripeClient(&cfg)
			if test.want && (err != nil || client == nil) {
				t.Fatalf("test key rejected: %v", err)
			}
			if !test.want && (err == nil || client != nil) {
				t.Fatal("accepted a key that cannot be used for test payments")
			}
		})
	}
}
