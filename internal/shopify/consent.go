// Package shopify contains the privacy-preserving primitives used by Shopify
// customer synchronisation.
package shopify

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"strings"
	"time"
)

// Consent is Shopify's email marketing consent state. Unknown and pending are
// deliberately distinct from an explicit opt-in.
type Consent string

const (
	ConsentUnknown      Consent = "unknown"
	ConsentPending      Consent = "pending"
	ConsentSubscribed   Consent = "subscribed"
	ConsentUnsubscribed Consent = "unsubscribed"
)

// ParseConsent maps Shopify's consent representation to a closed set. Only an
// explicitly subscribed state is considered permission to send.
func ParseConsent(state string) Consent {
	switch strings.ToUpper(strings.TrimSpace(state)) {
	case "SUBSCRIBED":
		return ConsentSubscribed
	case "UNSUBSCRIBED":
		return ConsentUnsubscribed
	case "PENDING":
		return ConsentPending
	default:
		return ConsentUnknown
	}
}

// MaySubscribe returns true only for an explicit Shopify opt-in.
func (c Consent) MaySubscribe() bool { return c == ConsentSubscribed }

// HasExplicitEmailOptIn requires Shopify's positive subscription state, a
// recorded consent time, and a known opt-in method. Unknown or legacy opt-in
// evidence stays out of sendable Listmonk subscriptions.
func HasExplicitEmailOptIn(state, optInLevel string, consentUpdatedAt time.Time) bool {
	if ParseConsent(state) != ConsentSubscribed || consentUpdatedAt.IsZero() {
		return false
	}
	switch strings.ToUpper(strings.TrimSpace(optInLevel)) {
	case "SINGLE_OPT_IN", "CONFIRMED_OPT_IN":
		return true
	default:
		return false
	}
}

// ResolveConsent applies the privacy-first default for states without enough
// timestamped evidence to establish which explicit decision is newer.
func ResolveConsent(shopify, listmonk Consent, shopifyAt, listmonkAt time.Time) Consent {
	if shopify == ConsentUnsubscribed || listmonk == ConsentUnsubscribed {
		if shopifyAt.IsZero() || listmonkAt.IsZero() || shopifyAt.Equal(listmonkAt) {
			return ConsentUnsubscribed
		}
		if shopifyAt.After(listmonkAt) && shopify == ConsentSubscribed {
			return ConsentSubscribed
		}
		return ConsentUnsubscribed
	}
	if shopify == ConsentSubscribed && listmonk == ConsentSubscribed {
		return ConsentSubscribed
	}
	return ConsentUnsubscribed
}

// VerifyWebhook verifies Shopify's base64-encoded HMAC-SHA256 signature over
// the exact raw request body.
func VerifyWebhook(body []byte, signature, secret string) bool {
	if len(body) == 0 || signature == "" || secret == "" {
		return false
	}
	want, err := base64.StdEncoding.DecodeString(signature)
	if err != nil {
		return false
	}
	h := hmac.New(sha256.New, []byte(secret))
	_, _ = h.Write(body)
	return hmac.Equal(want, h.Sum(nil))
}
