package httpapi

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"jeepay-go/internal/pay"
	"jeepay-go/internal/sign"
)

func TestAuthenticationAndRawBodyBinding(t *testing.T) {
	store, err := pay.Open(filepath.Join(t.TempDir(), "orders.json"))
	if err != nil {
		t.Fatal(err)
	}
	service := pay.NewService(store, false)
	if _, err := service.CreateMerchant("M1", "Test Merchant"); err != nil {
		t.Fatal(err)
	}
	app, err := service.CreateApp("M1", "A1", "Test App", false)
	if err != nil {
		t.Fatal(err)
	}
	handler := New(service, "admin-test", "channel-test", slog.New(slog.NewTextHandler(io.Discard, nil)))
	valid := `{"mchOrderNo":"O1","subject":"Coffee","amount":1000}`
	path := "/api/pay/unifiedOrder"
	now := time.Now()
	cases := []struct {
		name, sentBody, signedBody string
		age                        time.Duration
		want                       int
	}{
		{"valid", valid, valid, 0, http.StatusOK},
		{"changed amount", strings.Replace(valid, "1000", "2000", 1), valid, 0, http.StatusUnauthorized},
		{"expired", valid, valid, 6 * time.Minute, http.StatusUnauthorized},
		{"unknown field", `{"amount":100,"unknown":true}`, `{"amount":100,"unknown":true}`, 0, http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(tc.sentBody))
			timestamp := strconv.FormatInt(now.Add(-tc.age).Unix(), 10)
			request.Header.Set(sign.AppHeader, app.ID)
			request.Header.Set(sign.TimeHeader, timestamp)
			request.Header.Set(sign.SignatureHeader, sign.Request(app.Secret, app.ID, timestamp, request, []byte(tc.signedBody)))
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != tc.want {
				t.Fatalf("status = %d, want %d, response = %s", response.Code, tc.want, response.Body)
			}
		})
	}
	request := httptest.NewRequest(http.MethodPost, "/channel/mock/payment", strings.NewReader("{}"))
	request.Header.Set("Authorization", "Bearer admin-test")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("admin token authorized a channel callback: %d", response.Code)
	}
}
