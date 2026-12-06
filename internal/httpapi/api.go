package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"jeepay-go/internal/pay"
	"jeepay-go/internal/sign"
)

const maxBody = 64 << 10

type API struct {
	service *pay.Service
	logger  *slog.Logger
}

type envelope struct {
	Code    string `json:"code"`
	Message string `json:"message,omitempty"`
	Data    any    `json:"data,omitempty"`
}

type operation func(*http.Request, []byte, pay.App) (any, error)

func New(service *pay.Service, adminToken, channelToken string, logger *slog.Logger) http.Handler {
	api := &API{service: service, logger: logger}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		write(w, http.StatusOK, envelope{Code: "OK", Data: map[string]string{"status": "up"}})
	})
	mux.HandleFunc("POST /admin/merchants", api.protected(adminToken, http.StatusCreated, api.createMerchant))
	mux.HandleFunc("POST /admin/merchants/{mchNo}/apps", api.protected(adminToken, http.StatusCreated, api.createApp))
	mux.HandleFunc("POST /api/pay/unifiedOrder", api.merchant(api.createOrder))
	mux.HandleFunc("GET /api/pay/query", api.merchant(api.queryOrder))
	mux.HandleFunc("POST /api/pay/close", api.merchant(api.closeOrder))
	mux.HandleFunc("POST /api/refund/refundOrder", api.merchant(api.createRefund))
	mux.HandleFunc("GET /api/refund/query", api.merchant(api.queryRefund))
	mux.HandleFunc("POST /channel/mock/payment", api.protected(channelToken, http.StatusOK, api.confirmPayment))
	mux.HandleFunc("POST /channel/mock/refund", api.protected(channelToken, http.StatusOK, api.confirmRefund))
	return mux
}

func (api *API) protected(token string, status int, op operation) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		authorization := r.Header.Get("Authorization")
		bearer, ok := strings.CutPrefix(authorization, "Bearer ")
		if token == "" || !ok || !sign.Equal(token, bearer) {
			write(w, http.StatusUnauthorized, envelope{Code: "UNAUTHORIZED"})
			return
		}
		data, ok := read(w, r)
		if ok {
			api.respond(w, status, r, data, pay.App{}, op)
		}
	}
}

func (api *API) merchant(op operation) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		appID, timestamp := r.Header.Get(sign.AppHeader), r.Header.Get(sign.TimeHeader)
		app, ok := api.service.App(appID)
		if !ok || !sign.Fresh(timestamp, time.Now()) {
			write(w, http.StatusUnauthorized, envelope{Code: "UNAUTHORIZED"})
			return
		}
		data, ok := read(w, r)
		if !ok {
			return
		}
		expected := sign.Request(app.Secret, app.ID, timestamp, r, data)
		if !sign.Equal(expected, r.Header.Get(sign.SignatureHeader)) {
			write(w, http.StatusUnauthorized, envelope{Code: "UNAUTHORIZED"})
			return
		}
		api.respond(w, http.StatusOK, r, data, app, op)
	}
}

func read(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	defer r.Body.Close()
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err == nil {
		return data, true
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		write(w, http.StatusRequestEntityTooLarge, envelope{Code: "BODY_TOO_LARGE"})
	} else {
		write(w, http.StatusBadRequest, envelope{Code: "INVALID_BODY"})
	}
	return nil, false
}

func decode[T any](data []byte) (T, error) {
	var value T
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&value); err != nil {
		return value, pay.ErrInvalid
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return value, pay.ErrInvalid
	}
	return value, nil
}

func query(r *http.Request, first, second string) (string, string, error) {
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(values) != 1 {
		return "", "", pay.ErrInvalid
	}
	for key, entries := range values {
		if (key != first && key != second) || len(entries) != 1 || entries[0] == "" {
			return "", "", pay.ErrInvalid
		}
	}
	return values.Get(first), values.Get(second), nil
}

func (api *API) respond(w http.ResponseWriter, status int, r *http.Request, data []byte, app pay.App, op operation) {
	result, err := op(r, data, app)
	switch {
	case err == nil:
		write(w, status, envelope{Code: "OK", Data: result})
	case errors.Is(err, pay.ErrInvalid):
		write(w, http.StatusBadRequest, envelope{Code: "INVALID_REQUEST", Message: err.Error()})
	case errors.Is(err, pay.ErrNotFound):
		write(w, http.StatusNotFound, envelope{Code: "NOT_FOUND", Message: err.Error()})
	case errors.Is(err, pay.ErrConflict), errors.Is(err, pay.ErrState):
		write(w, http.StatusConflict, envelope{Code: "CONFLICT", Message: err.Error()})
	default:
		api.logger.Error("request failed", "method", r.Method, "error", err)
		write(w, http.StatusInternalServerError, envelope{Code: "INTERNAL_ERROR"})
	}
}

func write(w http.ResponseWriter, status int, body envelope) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func (api *API) createMerchant(r *http.Request, data []byte, _ pay.App) (any, error) {
	body, err := decode[struct {
		ID   string `json:"mchNo"`
		Name string `json:"name"`
	}](data)
	if err != nil {
		return nil, err
	}
	return api.service.CreateMerchant(body.ID, body.Name)
}

func (api *API) createApp(r *http.Request, data []byte, _ pay.App) (any, error) {
	body, err := decode[struct {
		ID     string `json:"appId"`
		Name   string `json:"name"`
		Notify bool   `json:"notify"`
	}](data)
	if err != nil {
		return nil, err
	}
	return api.service.CreateApp(r.PathValue("mchNo"), body.ID, body.Name, body.Notify)
}

func (api *API) createOrder(_ *http.Request, data []byte, app pay.App) (any, error) {
	body, err := decode[pay.CreateOrder](data)
	if err != nil {
		return nil, err
	}
	return api.service.CreateOrder(app, body)
}

func (api *API) queryOrder(r *http.Request, _ []byte, app pay.App) (any, error) {
	id, merchantNo, err := query(r, "payOrderId", "mchOrderNo")
	if err != nil {
		return nil, err
	}
	return api.service.QueryOrder(app.ID, id, merchantNo)
}

func (api *API) closeOrder(_ *http.Request, data []byte, app pay.App) (any, error) {
	body, err := decode[struct {
		ID string `json:"payOrderId"`
	}](data)
	if err != nil {
		return nil, err
	}
	return api.service.CloseOrder(app.ID, body.ID)
}

func (api *API) createRefund(_ *http.Request, data []byte, app pay.App) (any, error) {
	body, err := decode[pay.CreateRefund](data)
	if err != nil {
		return nil, err
	}
	return api.service.CreateRefund(app.ID, body)
}

func (api *API) queryRefund(r *http.Request, _ []byte, app pay.App) (any, error) {
	id, merchantNo, err := query(r, "refundOrderId", "mchRefundNo")
	if err != nil {
		return nil, err
	}
	return api.service.QueryRefund(app.ID, id, merchantNo)
}

func (api *API) confirmPayment(_ *http.Request, data []byte, _ pay.App) (any, error) {
	body, err := decode[pay.ChannelPayment](data)
	if err != nil {
		return nil, err
	}
	return api.service.ConfirmPayment(body)
}

func (api *API) confirmRefund(_ *http.Request, data []byte, _ pay.App) (any, error) {
	body, err := decode[struct {
		ID        string `json:"refundOrderId"`
		Amount    int64  `json:"refundAmount"`
		Succeeded *bool  `json:"succeeded"`
	}](data)
	if err != nil || body.Succeeded == nil {
		return nil, pay.ErrInvalid
	}
	return api.service.ConfirmRefund(pay.ChannelRefund{
		RefundID: body.ID, Amount: body.Amount, Succeeded: *body.Succeeded,
	})
}
