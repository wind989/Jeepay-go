package httpapi

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"jeepay-go/internal/pay"
	"jeepay-go/internal/sign"
)

//go:embed console/*
var consoleFiles embed.FS

var consoleTemplate = template.Must(template.New("console.html").Funcs(template.FuncMap{
	"money":  func(cents int64) string { return fmt.Sprintf("¥%d.%02d", cents/100, cents%100) },
	"amount": func(cents int64) string { return fmt.Sprintf("%d.%02d", cents/100, cents%100) },
	"date": func(t time.Time) string {
		return t.In(time.FixedZone("CST", 8*60*60)).Format("2006-01-02 15:04:05")
	},
	"status": func(status pay.Status, refund bool) string {
		if refund && status == pay.Pending {
			return "退款处理中"
		}
		labels := map[pay.Status]string{
			pay.Pending: "待支付", pay.Paid: "已支付", pay.Closed: "已关闭",
			pay.Refunded: "已全额退款", pay.RefundSucceeded: "退款成功", pay.RefundFailed: "退款失败",
		}
		return labels[status]
	},
	"event": func(name string) string {
		switch name {
		case "PAYMENT_SUCCEEDED":
			return "支付成功"
		case "REFUND_SUCCEEDED":
			return "退款成功"
		case "REFUND_FAILED":
			return "退款失败"
		default:
			return name
		}
	},
}).ParseFS(consoleFiles, "console/*.html"))

const consoleSessionHours = 8

type browserConsole struct {
	api                      *API
	adminToken, channelToken string
	key                      []byte
}

type consoleUser struct {
	Role     string
	App      pay.App
	SignedIn bool
}

func (u consoleUser) admin() bool { return u.Role == "manager" }

type metric struct {
	Label, Section string
	Total          int64
}

type consoleView struct {
	Role, Base, Portal, Title, Section string
	Problem, Notice                    string
	Reference, ReturnURL               string
	CheckoutPath, CheckoutURL          string
	CheckoutExpires                    time.Time
	Admin, SignedIn, NotifyEnabled     bool
	New                                bool
	App                                pay.PublicApp
	IssuedApp                          *pay.App
	Filter                             pay.ConsoleFilter
	Total                              int64
	Previous, Next                     string
	Metrics                            []metric
	Merchants                          []pay.Merchant
	Apps                               []pay.PublicApp
	Orders                             []pay.Order
	Refunds                            []pay.Refund
	Deliveries                         []pay.Delivery
	Order                              pay.Order
	Refund                             pay.Refund
}

func (api *API) addConsole(router *gin.Engine, adminToken, channelToken string) {
	console := &browserConsole{api: api, adminToken: adminToken, channelToken: channelToken, key: []byte(rand.Text())}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		console.render(w, 200, consoleView{Section: "landing", Title: "支付控制台"})
	})
	assets, err := fs.Sub(consoleFiles, "console")
	if err != nil {
		panic(err)
	}
	mux.HandleFunc("GET /console.css", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFileFS(w, r, assets, "console.css")
	})
	for _, role := range []string{"manager", "merchant"} {
		base := "/" + role
		mux.HandleFunc("GET "+base+"/login", func(w http.ResponseWriter, r *http.Request) {
			console.render(w, 200, console.page(consoleUser{Role: role}, "login", "登录"))
		})
		mux.HandleFunc("POST "+base+"/login", func(w http.ResponseWriter, r *http.Request) {
			console.login(w, r, role)
		})
		mux.HandleFunc("POST "+base+"/logout", func(w http.ResponseWriter, r *http.Request) {
			console.setSession(w, r, role, "", -1)
			http.Redirect(w, r, base+"/login", http.StatusSeeOther)
		})
		mux.HandleFunc("GET "+base+"/{$}", console.require(role, console.dashboard))
		for section, title := range map[string]string{
			"orders": "支付订单", "refunds": "退款订单", "deliveries": "商户通知",
		} {
			mux.HandleFunc("GET "+base+"/"+section, console.require(role, func(w http.ResponseWriter, r *http.Request, u consoleUser) {
				console.list(w, r, u, section, title)
			}))
		}
		mux.HandleFunc("GET "+base+"/orders/{id}", console.require(role, console.orderDetail))
		mux.HandleFunc("GET "+base+"/refunds/{id}", console.require(role, console.refundDetail))
	}
	manager := func(handler consoleAction) http.HandlerFunc { return console.require("manager", handler) }
	merchant := func(handler consoleAction) http.HandlerFunc { return console.require("merchant", handler) }
	mux.HandleFunc("GET /manager/merchants", manager(func(w http.ResponseWriter, r *http.Request, u consoleUser) {
		console.list(w, r, u, "merchants", "商户管理")
	}))
	mux.HandleFunc("GET /manager/apps", manager(func(w http.ResponseWriter, r *http.Request, u consoleUser) {
		console.list(w, r, u, "apps", "应用管理")
	}))
	mux.HandleFunc("POST /manager/merchants", manager(console.createMerchant))
	mux.HandleFunc("POST /manager/apps", manager(console.createApp))
	mux.HandleFunc("POST /manager/orders/{id}/simulate", manager(console.simulatePayment))
	mux.HandleFunc("POST /manager/refunds/{id}/simulate", manager(console.simulateRefund))
	mux.HandleFunc("GET /merchant/app", merchant(func(w http.ResponseWriter, r *http.Request, u consoleUser) {
		console.render(w, 200, console.page(u, "app", "我的应用"))
	}))
	mux.HandleFunc("POST /merchant/orders", merchant(console.createOrder))
	mux.HandleFunc("POST /merchant/orders/{id}/close", merchant(console.closeOrder))
	mux.HandleFunc("POST /merchant/orders/{id}/refund", merchant(console.createRefund))
	mux.HandleFunc("POST /merchant/orders/{id}/checkout", merchant(console.issueCheckout))
	mux.HandleFunc("GET /checkout/{token}", console.checkout)
	mux.HandleFunc("POST /checkout/{token}", console.checkout)

	browser := http.NewCrossOriginProtection().Handler(mux)
	router.GET("/", gin.WrapH(browser))
	router.GET("/console.css", gin.WrapH(browser))
	router.Any("/checkout/*path", gin.WrapH(browser))
	for _, prefix := range []string{"/manager", "/merchant"} {
		router.GET(prefix, func(c *gin.Context) { c.Redirect(http.StatusTemporaryRedirect, prefix+"/") })
		router.Any(prefix+"/*path", gin.WrapH(browser))
	}
}

type consoleAction func(http.ResponseWriter, *http.Request, consoleUser)

func (c *browserConsole) require(role string, action consoleAction) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		subject, valid := c.session(r, role)
		if !valid {
			http.Redirect(w, r, "/"+role+"/login", http.StatusSeeOther)
			return
		}
		user := consoleUser{Role: role, SignedIn: true}
		if !user.admin() {
			var err error
			user.App, err = c.api.service.WithContext(r.Context()).FindApp(subject)
			if errors.Is(err, pay.ErrNotFound) {
				c.setSession(w, r, role, "", -1)
				http.Redirect(w, r, "/merchant/login", http.StatusSeeOther)
				return
			}
			if err != nil {
				c.showError(w, user, err, "")
				return
			}
		}
		if r.Method == http.MethodPost {
			if !consoleForm(w, r) {
				c.showError(w, user, pay.ErrInvalid, r.URL.Path)
				return
			}
			if !user.admin() && c.api.options.Limiter != nil {
				allowed, wait, err := c.api.options.Limiter.Allow(r.Context(), user.App.ID)
				if err != nil {
					c.showError(w, user, err, "/merchant/")
					return
				}
				if !allowed {
					w.Header().Set("Retry-After", strconv.FormatInt(max(1, int64((wait+time.Second-1)/time.Second)), 10))
					view := c.page(user, "result", "请稍后重试")
					view.Problem, view.ReturnURL = "当前应用操作过于频繁。", "/merchant/orders"
					c.render(w, http.StatusTooManyRequests, view)
					return
				}
			}
		}
		action(w, r, user)
	}
}

func consoleForm(w http.ResponseWriter, r *http.Request) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	defer r.Body.Close()
	return r.ParseForm() == nil
}

func (c *browserConsole) proof(role, payload string) string {
	h := hmac.New(sha256.New, c.key)
	_, _ = io.WriteString(h, role+":"+payload)
	return base64.RawURLEncoding.EncodeToString(h.Sum(nil))
}

func consoleCookieName(role string) string { return "ipay_" + role }

func (c *browserConsole) setSession(w http.ResponseWriter, r *http.Request, role, subject string, maxAge int) {
	value := ""
	if maxAge > 0 {
		payload := subject + ":" + strconv.FormatInt(time.Now().Unix()+int64(maxAge), 10)
		value = payload + "." + c.proof(role, payload)
	}
	http.SetCookie(w, &http.Cookie{
		Name: consoleCookieName(role), Value: value, Path: "/" + role + "/", MaxAge: maxAge,
		HttpOnly: true, Secure: r.TLS != nil, SameSite: http.SameSiteStrictMode,
	})
}

func (c *browserConsole) session(r *http.Request, role string) (string, bool) {
	cookie, err := r.Cookie(consoleCookieName(role))
	if err != nil {
		return "", false
	}
	payload, proof, ok := strings.Cut(cookie.Value, ".")
	if !ok || !sign.Equal(c.proof(role, payload), proof) {
		return "", false
	}
	subject, deadline, _ := strings.Cut(payload, ":")
	expires, err := strconv.ParseInt(deadline, 10, 64)
	return subject, err == nil && expires > time.Now().Unix()
}

func (c *browserConsole) login(w http.ResponseWriter, r *http.Request, role string) {
	view := c.page(consoleUser{Role: role}, "login", "登录")
	valid, subject := false, "operator"
	if consoleForm(w, r) {
		credential := r.PostForm.Get("credential")
		if role == "manager" {
			valid = c.adminToken != "" && sign.Equal(c.adminToken, credential)
		} else if subject = strings.TrimSpace(r.PostForm.Get("appId")); pay.ValidID(subject) {
			app, err := c.api.service.WithContext(r.Context()).FindApp(subject)
			if err != nil && !errors.Is(err, pay.ErrNotFound) {
				c.showError(w, consoleUser{Role: role}, err, view.Base+"/login")
				return
			}
			valid = err == nil && sign.Equal(app.Secret, credential)
		}
	}
	if !valid {
		view.Problem, view.App.ID = "登录凭据有误，请检查后重试。", r.PostForm.Get("appId")
		c.render(w, http.StatusUnauthorized, view)
		return
	}
	c.setSession(w, r, role, subject, int((consoleSessionHours*time.Hour)/time.Second))
	http.Redirect(w, r, view.Base+"/", http.StatusSeeOther)
}

func (c *browserConsole) page(user consoleUser, section, title string) consoleView {
	portal := "商户后台"
	if user.admin() {
		portal = "运营后台"
	}
	return consoleView{Role: user.Role, Base: "/" + user.Role, Portal: portal, Title: title, Section: section,
		Admin: user.admin(), SignedIn: user.SignedIn,
		App: user.App.Public(), NotifyEnabled: c.api.service.NotifyEnabled()}
}

func (c *browserConsole) render(w http.ResponseWriter, status int, view consoleView) {
	c.renderHTML(w, status, "console.html", view)
}

func (c *browserConsole) renderHTML(w http.ResponseWriter, status int, name string, view any) {
	var body bytes.Buffer
	if err := consoleTemplate.ExecuteTemplate(&body, name, view); err != nil {
		c.api.logger.Error("render console", "template", name, "error", err)
		http.Error(w, "Unable to render the console", http.StatusInternalServerError)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "same-origin")
	if name == "checkout.html" {
		h.Set("Referrer-Policy", "no-referrer")
	}
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
	w.WriteHeader(status)
	_, _ = body.WriteTo(w)
}

func (c *browserConsole) showError(w http.ResponseWriter, user consoleUser, err error, back string) {
	view := c.page(user, "result", "操作未完成")
	if back == "" {
		back = view.Base + "/"
	}
	view.ReturnURL = back
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, pay.ErrInvalid):
		status, view.Problem = http.StatusBadRequest, "请检查输入。编号仅支持英文字母、数字、下划线和连字符，金额最多保留两位小数。"
	case errors.Is(err, pay.ErrNotFound):
		status, view.Problem = http.StatusNotFound, "没有找到对应记录。"
	case errors.Is(err, pay.ErrConflict):
		status, view.Problem = http.StatusConflict, "编号已存在，或请求与现有记录冲突。"
	case errors.Is(err, pay.ErrState):
		status, view.Problem = http.StatusConflict, "当前订单状态或剩余退款金额不允许此操作。"
	default:
		c.api.logger.Error("console operation failed", "error", err)
		view.Problem = "服务暂时无法处理请求，请稍后重试。"
	}
	c.render(w, status, view)
}

func (c *browserConsole) dashboard(w http.ResponseWriter, r *http.Request, user consoleUser) {
	view := c.page(user, "dashboard", "概览")
	s := c.api.service.WithContext(r.Context())
	filter := pay.ConsoleFilter{AppID: user.App.ID}
	if user.admin() {
		merchants, err := s.ListMerchants(filter)
		if err != nil {
			c.showError(w, user, err, "")
			return
		}
		apps, err := s.ListApps(filter)
		if err != nil {
			c.showError(w, user, err, "")
			return
		}
		view.Metrics = append(view.Metrics, metric{"商户", "merchants", merchants.Total}, metric{"应用", "apps", apps.Total})
	}
	orders, err := s.ListOrders(filter)
	if err != nil {
		c.showError(w, user, err, "")
		return
	}
	refunds, err := s.ListRefunds(filter)
	if err != nil {
		c.showError(w, user, err, "")
		return
	}
	view.Metrics = append(view.Metrics, metric{"支付订单", "orders", orders.Total}, metric{"退款订单", "refunds", refunds.Total})
	view.Orders = orders.Items[:min(5, len(orders.Items))]
	c.render(w, 200, view)
}

func (c *browserConsole) list(w http.ResponseWriter, r *http.Request, user consoleUser, section, title string) {
	view := c.page(user, section, title)
	q := r.URL.Query()
	page, _ := strconv.Atoi(q.Get("page"))
	view.Filter = pay.ConsoleFilter{
		Page: min(max(1, page), 1_000_000), Search: strings.TrimSpace(q.Get("q")),
		MerchantID: strings.TrimSpace(q.Get("mchNo")), AppID: user.App.ID, Status: pay.Status(q.Get("status")),
	}
	if user.admin() {
		view.Filter.AppID = strings.TrimSpace(q.Get("appId"))
	}
	view.New = q.Get("new") == "1"
	if section == "orders" && view.New && !user.admin() {
		view.Reference = "WEB-" + rand.Text()
	}
	view.Notice = map[string]string{
		"merchant": "商户已创建。", "order": "订单已创建。", "closed": "订单已关闭。",
		"refund": "退款单已创建，等待模拟渠道处理。", "paid": "模拟支付结果已录入。", "refunded": "模拟退款结果已录入。",
	}[q.Get("done")]
	s := c.api.service.WithContext(r.Context())
	var err error
	switch section {
	case "merchants":
		var page pay.Page[pay.Merchant]
		page, err = s.ListMerchants(view.Filter)
		view.Merchants, view.Total = page.Items, page.Total
	case "apps":
		var page pay.Page[pay.PublicApp]
		page, err = s.ListApps(view.Filter)
		view.Apps, view.Total = page.Items, page.Total
	case "orders":
		var page pay.Page[pay.Order]
		page, err = s.ListOrders(view.Filter)
		view.Orders, view.Total = page.Items, page.Total
	case "refunds":
		var page pay.Page[pay.Refund]
		page, err = s.ListRefunds(view.Filter)
		view.Refunds, view.Total = page.Items, page.Total
	case "deliveries":
		var page pay.Page[pay.Delivery]
		page, err = s.ListDeliveries(view.Filter)
		view.Deliveries, view.Total = page.Items, page.Total
	}
	if err != nil {
		c.showError(w, user, err, "")
		return
	}
	q.Del("new")
	q.Del("done")
	if view.Filter.Page > 1 {
		q.Set("page", strconv.Itoa(view.Filter.Page-1))
		view.Previous = "?" + q.Encode()
	}
	if int64(view.Filter.Page*pay.ConsolePageSize) < view.Total {
		q.Set("page", strconv.Itoa(view.Filter.Page+1))
		view.Next = "?" + q.Encode()
	}
	c.render(w, 200, view)
}

func requestedApp(r *http.Request, user consoleUser) string {
	if user.admin() {
		return r.URL.Query().Get("appId")
	}
	return user.App.ID
}

func (c *browserConsole) orderDetail(w http.ResponseWriter, r *http.Request, user consoleUser) {
	view := c.page(user, "order", "订单详情")
	order, err := c.api.service.WithContext(r.Context()).QueryOrder(requestedApp(r, user), r.PathValue("id"), "")
	if err != nil {
		c.showError(w, user, err, view.Base+"/orders")
		return
	}
	view.Order, view.Reference = order, "WEB-"+rand.Text()
	c.render(w, 200, view)
}

func (c *browserConsole) refundDetail(w http.ResponseWriter, r *http.Request, user consoleUser) {
	view := c.page(user, "refund", "退款详情")
	refund, err := c.api.service.WithContext(r.Context()).QueryRefund(requestedApp(r, user), r.PathValue("id"), "")
	if err != nil {
		c.showError(w, user, err, view.Base+"/refunds")
		return
	}
	view.Refund = refund
	c.render(w, 200, view)
}

func (c *browserConsole) createMerchant(w http.ResponseWriter, r *http.Request, user consoleUser) {
	_, err := c.api.service.WithContext(r.Context()).CreateMerchant(strings.TrimSpace(r.PostForm.Get("mchNo")), strings.TrimSpace(r.PostForm.Get("name")))
	if err != nil {
		c.showError(w, user, err, "/manager/merchants?new=1")
		return
	}
	http.Redirect(w, r, "/manager/merchants?done=merchant", http.StatusSeeOther)
}

func (c *browserConsole) createApp(w http.ResponseWriter, r *http.Request, user consoleUser) {
	merchantID := strings.TrimSpace(r.PostForm.Get("mchNo"))
	app, err := c.api.service.WithContext(r.Context()).CreateApp(merchantID,
		strings.TrimSpace(r.PostForm.Get("appId")), strings.TrimSpace(r.PostForm.Get("name")), r.PostForm.Get("notify") == "on")
	if err != nil {
		c.showError(w, user, err, "/manager/apps?new=1&mchNo="+url.QueryEscape(merchantID))
		return
	}
	view := c.page(user, "issued", "应用已创建")
	view.IssuedApp = &app
	c.render(w, http.StatusCreated, view)
}

func parseConsoleAmount(input string) (int64, error) {
	whole, fraction, _ := strings.Cut(strings.TrimSpace(input), ".")
	if whole == "" || len(whole) > 10 || len(fraction) > 2 {
		return 0, pay.ErrInvalid
	}
	cents := whole + fraction + strings.Repeat("0", 2-len(fraction))
	for _, digit := range cents {
		if digit < '0' || digit > '9' {
			return 0, pay.ErrInvalid
		}
	}
	amount, err := strconv.ParseInt(cents, 10, 64)
	if err != nil {
		return 0, pay.ErrInvalid
	}
	return amount, pay.ValidateAmount(amount)
}

func (c *browserConsole) createOrder(w http.ResponseWriter, r *http.Request, user consoleUser) {
	amount, err := parseConsoleAmount(r.PostForm.Get("amount"))
	if err == nil {
		_, err = c.api.service.WithContext(r.Context()).CreateOrder(user.App, pay.CreateOrder{
			MerchantOrderNo: strings.TrimSpace(r.PostForm.Get("mchOrderNo")),
			Subject:         strings.TrimSpace(r.PostForm.Get("subject")), Amount: amount,
		})
	}
	if err != nil {
		c.showError(w, user, err, "/merchant/orders?new=1")
		return
	}
	http.Redirect(w, r, "/merchant/orders?done=order", http.StatusSeeOther)
}

func (c *browserConsole) closeOrder(w http.ResponseWriter, r *http.Request, user consoleUser) {
	id := r.PathValue("id")
	if _, err := c.api.service.WithContext(r.Context()).CloseOrder(user.App.ID, id); err != nil {
		c.showError(w, user, err, "/merchant/orders")
		return
	}
	http.Redirect(w, r, "/merchant/orders?done=closed", http.StatusSeeOther)
}

func (c *browserConsole) createRefund(w http.ResponseWriter, r *http.Request, user consoleUser) {
	id := r.PathValue("id")
	amount, err := parseConsoleAmount(r.PostForm.Get("amount"))
	if err == nil {
		_, err = c.api.service.WithContext(r.Context()).CreateRefund(user.App.ID, pay.CreateRefund{
			OrderID: id, MerchantRefundNo: strings.TrimSpace(r.PostForm.Get("mchRefundNo")),
			Reason: strings.TrimSpace(r.PostForm.Get("reason")), Amount: amount,
		})
	}
	if err != nil {
		c.showError(w, user, err, "/merchant/orders/"+url.PathEscape(id))
		return
	}
	http.Redirect(w, r, "/merchant/refunds?done=refund", http.StatusSeeOther)
}

func (c *browserConsole) checkChannel(w http.ResponseWriter, r *http.Request, user consoleUser, back string) bool {
	if c.channelToken != "" && sign.Equal(c.channelToken, r.PostForm.Get("channelToken")) {
		return true
	}
	view := c.page(user, "result", "渠道令牌有误")
	view.Problem, view.ReturnURL = "请使用本机配置中的模拟渠道令牌。", back
	c.render(w, http.StatusUnauthorized, view)
	return false
}

func (c *browserConsole) simulatePayment(w http.ResponseWriter, r *http.Request, user consoleUser) {
	back := "/manager/orders"
	if !c.checkChannel(w, r, user, back) {
		return
	}
	s := c.api.service.WithContext(r.Context())
	order, err := s.QueryOrder(r.PostForm.Get("appId"), r.PathValue("id"), "")
	if err == nil {
		_, err = s.ConfirmPayment(pay.ChannelPayment{
			OrderID: order.ID, ChannelOrderID: order.ChannelOrderID, Amount: order.Amount, Currency: order.Currency,
		})
	}
	if err != nil {
		c.showError(w, user, err, back)
		return
	}
	http.Redirect(w, r, back+"?done=paid", http.StatusSeeOther)
}

func (c *browserConsole) simulateRefund(w http.ResponseWriter, r *http.Request, user consoleUser) {
	back := "/manager/refunds"
	if !c.checkChannel(w, r, user, back) {
		return
	}
	s := c.api.service.WithContext(r.Context())
	refund, err := s.QueryRefund(r.PostForm.Get("appId"), r.PathValue("id"), "")
	result := r.PostForm.Get("result")
	if err == nil {
		if result != "succeeded" && result != "failed" {
			err = pay.ErrInvalid
		} else {
			_, err = s.ConfirmRefund(pay.ChannelRefund{RefundID: refund.ID, Amount: refund.Amount, Succeeded: result == "succeeded"})
		}
	}
	if err != nil {
		c.showError(w, user, err, back)
		return
	}
	http.Redirect(w, r, back+"?done=refunded", http.StatusSeeOther)
}
