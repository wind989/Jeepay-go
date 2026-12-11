package sign

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	AppHeader       = "X-App-Id"
	TimeHeader      = "X-Timestamp"
	SignatureHeader = "X-Signature"
	EventHeader     = "X-Event-Id"
)

func mac(secret string, fields ...string) string {
	signature := hmac.New(sha256.New, []byte(secret))
	signature.Write([]byte(strings.Join(fields, "\n")))
	return hex.EncodeToString(signature.Sum(nil))
}

func bodyDigest(body []byte) string {
	digest := sha256.Sum256(body)
	return hex.EncodeToString(digest[:])
}

func Request(secret, appID, timestamp string, r *http.Request, body []byte) string {
	return mac(secret, "jeepay-merchant-v1", appID, timestamp,
		r.Method, r.URL.EscapedPath(), r.URL.RawQuery, bodyDigest(body))
}

func Webhook(secret, appID, timestamp, eventID string, body []byte) string {
	return mac(secret, "jeepay-notify-v1", appID, timestamp, eventID, bodyDigest(body))
}

func CheckoutLink(secret, appID, orderID, expires string) string {
	return mac(secret, "ipay-mock-checkout-v1", appID, orderID, expires)
}

func Equal(a, b string) bool {
	return hmac.Equal([]byte(a), []byte(b))
}

func Fresh(timestamp string, now time.Time) bool {
	seconds, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		return false
	}
	const window = int64(5 * 60)
	return seconds >= now.Unix()-window && seconds <= now.Unix()+window
}
