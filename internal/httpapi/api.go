package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"jeepay-go/internal/pay"
	"jeepay-go/internal/sign"
)

const maxBody = 64 << 10

type API struct {
	service *pay.Service
	logger  *slog.Logger
	options Options
}

type Limiter interface {
	Allow(context.Context, string) (bool, time.Duration, error)
}

type Options struct {
	Metrics http.Handler
	Limiter Limiter
	Ready   func(context.Context) error
}

type envelope struct {
	Code    string `json:"code"`
	Message string `json:"message,omitempty"`
	Data    any    `json:"data,omitempty"`
}

type operation func(*http.Request, []byte, pay.App) (any, error)

func New(service *pay.Service, adminToken, channelToken string, logger *slog.Logger) http.Handler {
	return NewGateway(service, adminToken, channelToken, logger, Options{})
}

func NewGateway(service *pay.Service, adminToken, channelToken string, logger *slog.Logger, options Options) http.Handler {
	api := &API{service: service, logger: logger, options: options}
	router := gin.New()
	router.RedirectTrailingSlash = false
	router.HandleMethodNotAllowed = true
	router.Use(gin.CustomRecoveryWithWriter(io.Discard, func(c *gin.Context, _ any) {
		logger.Error("HTTP handler panic", "method", c.Request.Method, "route", c.FullPath())
		if !c.Writer.Written() {
			write(c.Writer, http.StatusInternalServerError, envelope{Code: "INTERNAL_ERROR"})
		}
		c.Abort()
	}))
	router.GET("/healthz", gin.WrapF(func(w http.ResponseWriter, r *http.Request) {
		write(w, http.StatusOK, envelope{Code: "OK", Data: map[string]string{"status": "up"}})
	}))
	router.GET("/readyz", gin.WrapF(api.ready))
	if options.Metrics != nil {
		router.GET("/metrics", gin.WrapF(func(w http.ResponseWriter, r *http.Request) {
			if !authorized(r, adminToken) {
				write(w, http.StatusUnauthorized, envelope{Code: "UNAUTHORIZED"})
				return
			}
			options.Metrics.ServeHTTP(w, r)
		}))
	}
	admin := router.Group("/admin/merchants")
	admin.POST("", gin.WrapF(api.protected(adminToken, http.StatusCreated, api.createMerchant)))
	admin.POST("/:mchNo/apps", func(c *gin.Context) {
		c.Request.SetPathValue("mchNo", c.Param("mchNo"))
		api.protected(adminToken, http.StatusCreated, api.createApp)(c.Writer, c.Request)
	})
	merchant := router.Group("/api")
	merchant.POST("/pay/unifiedOrder", gin.WrapF(api.merchant(api.createOrder)))
	merchant.GET("/pay/query", gin.WrapF(api.merchant(api.queryOrder)))
	merchant.POST("/pay/close", gin.WrapF(api.merchant(api.closeOrder)))
	merchant.POST("/refund/refundOrder", gin.WrapF(api.merchant(api.createRefund)))
	merchant.GET("/refund/query", gin.WrapF(api.merchant(api.queryRefund)))
	channel := router.Group("/channel/mock")
	channel.POST("/payment", gin.WrapF(api.protected(channelToken, http.StatusOK, api.confirmPayment)))
	channel.POST("/refund", gin.WrapF(api.protected(channelToken, http.StatusOK, api.confirmRefund)))
	api.addConsole(router, adminToken, channelToken)
	return router
}

func (api *API) ready(w http.ResponseWriter, r *http.Request) {
	if api.options.Ready != nil {
		ctx, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		if err := api.options.Ready(ctx); err != nil {
			write(w, http.StatusServiceUnavailable, envelope{Code: "NOT_READY"})
			return
		}
	}
	write(w, http.StatusOK, envelope{Code: "OK", Data: map[string]string{"status": "ready"}})
}

func authorized(r *http.Request, token string) bool {
	bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return token != "" && ok && sign.Equal(token, bearer)
}

func (api *API) protected(token string, status int, op operation) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r, token) {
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
		if !pay.ValidID(appID) || !sign.Fresh(timestamp, time.Now()) {
			write(w, http.StatusUnauthorized, envelope{Code: "UNAUTHORIZED"})
			return
		}
		app, err := api.service.WithContext(r.Context()).FindApp(appID)
		if errors.Is(err, pay.ErrNotFound) {
			write(w, http.StatusUnauthorized, envelope{Code: "UNAUTHORIZED"})
			return
		}
		if err != nil {
			api.logger.Error("load merchant application", "error", err)
			write(w, http.StatusServiceUnavailable, envelope{Code: "NOT_READY"})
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
		if api.options.Limiter != nil {
			allowed, retryAfter, err := api.options.Limiter.Allow(r.Context(), app.ID)
			if err != nil {
				api.logger.Warn("rate limit unavailable", "error", err)
				write(w, http.StatusServiceUnavailable, envelope{Code: "RATE_LIMIT_UNAVAILABLE"})
				return
			}
			if !allowed {
				seconds := max(1, int64((retryAfter+time.Second-1)/time.Second))
				w.Header().Set("Retry-After", strconv.FormatInt(seconds, 10))
				write(w, http.StatusTooManyRequests, envelope{Code: "RATE_LIMITED"})
				return
			}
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
	return api.service.WithContext(r.Context()).CreateMerchant(body.ID, body.Name)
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
	return api.service.WithContext(r.Context()).CreateApp(r.PathValue("mchNo"), body.ID, body.Name, body.Notify)
}

func (api *API) createOrder(r *http.Request, data []byte, app pay.App) (any, error) {
	body, err := decode[pay.CreateOrder](data)
	if err != nil {
		return nil, err
	}
	return api.service.WithContext(r.Context()).CreateOrder(app, body)
}

func (api *API) queryOrder(r *http.Request, _ []byte, app pay.App) (any, error) {
	id, merchantNo, err := query(r, "payOrderId", "mchOrderNo")
	if err != nil {
		return nil, err
	}
	return api.service.WithContext(r.Context()).QueryOrder(app.ID, id, merchantNo)
}

func (api *API) closeOrder(r *http.Request, data []byte, app pay.App) (any, error) {
	body, err := decode[struct {
		ID string `json:"payOrderId"`
	}](data)
	if err != nil {
		return nil, err
	}
	return api.service.WithContext(r.Context()).CloseOrder(app.ID, body.ID)
}

func (api *API) createRefund(r *http.Request, data []byte, app pay.App) (any, error) {
	body, err := decode[pay.CreateRefund](data)
	if err != nil {
		return nil, err
	}
	return api.service.WithContext(r.Context()).CreateRefund(app.ID, body)
}

func (api *API) queryRefund(r *http.Request, _ []byte, app pay.App) (any, error) {
	id, merchantNo, err := query(r, "refundOrderId", "mchRefundNo")
	if err != nil {
		return nil, err
	}
	return api.service.WithContext(r.Context()).QueryRefund(app.ID, id, merchantNo)
}

func (api *API) confirmPayment(r *http.Request, data []byte, _ pay.App) (any, error) {
	body, err := decode[pay.ChannelPayment](data)
	if err != nil {
		return nil, err
	}
	return api.service.WithContext(r.Context()).ConfirmPayment(body)
}

func (api *API) confirmRefund(r *http.Request, data []byte, _ pay.App) (any, error) {
	body, err := decode[struct {
		ID        string `json:"refundOrderId"`
		Amount    int64  `json:"refundAmount"`
		Succeeded *bool  `json:"succeeded"`
	}](data)
	if err != nil || body.Succeeded == nil {
		return nil, pay.ErrInvalid
	}
	return api.service.WithContext(r.Context()).ConfirmRefund(pay.ChannelRefund{
		RefundID: body.ID, Amount: body.Amount, Succeeded: *body.Succeeded,
	})
}
