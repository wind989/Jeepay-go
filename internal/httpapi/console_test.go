package httpapi

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"jeepay-go/internal/pay"
	"jeepay-go/internal/sign"
)

func TestConsoleCheckoutAndAppIsolation(t *testing.T) {
	store, err := pay.Open(filepath.Join(t.TempDir(), "payments.json"))
	if err != nil {
		t.Fatal(err)
	}
	s := pay.NewService(store, true)
	handler := New(s, "test-operator", "test-channel", slog.New(slog.NewTextHandler(io.Discard, nil)))

	request := func(method, path string, form url.Values, cookie *http.Cookie, crossSite bool, status int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(form.Encode()))
		if form != nil {
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		if crossSite {
			r.Header.Set("Sec-Fetch-Site", "cross-site")
		}
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s: HTTP %d, want %d", method, path, w.Code, status)
		}
		return w
	}
	login := func(role string, form url.Values) *http.Cookie {
		t.Helper()
		w := request("POST", "/"+role+"/login", form, nil, false, http.StatusSeeOther)
		cookies := w.Result().Cookies()
		if len(cookies) != 1 || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteStrictMode {
			t.Fatal("login did not return a restricted session cookie")
		}
		return cookies[0]
	}
	admin := login("manager", url.Values{"credential": {"test-operator"}})
	request("POST", "/manager/merchants", url.Values{"mchNo": {"M1"}, "name": {"演示商户"}}, admin, false, http.StatusSeeOther)
	for _, id := range []string{"Retail", "Other"} {
		request("POST", "/manager/apps", url.Values{"mchNo": {"M1"}, "appId": {id}, "name": {id}, "notify": {"on"}}, admin, false, http.StatusCreated)
	}
	app, err := s.FindApp("Retail")
	if err != nil {
		t.Fatal(err)
	}
	other, err := s.FindApp("Other")
	if err != nil {
		t.Fatal(err)
	}
	appPage := request("GET", "/manager/apps?mchNo=M1", nil, admin, false, http.StatusOK)
	if strings.Contains(appPage.Body.String(), app.Secret) {
		t.Fatal("application list exposed an application secret")
	}

	merchant := login("merchant", url.Values{"appId": {app.ID}, "credential": {app.Secret}})
	secondMerchant := login("merchant", url.Values{"appId": {other.ID}, "credential": {other.Secret}})
	request("GET", "/manager/orders", nil, merchant, false, http.StatusSeeOther)
	orderForm := url.Values{"mchOrderNo": {"WEB-TEST"}, "subject": {"浏览器测试订单"}, "amount": {"12.34"}}
	request("POST", "/merchant/orders", orderForm, merchant, true, http.StatusForbidden)
	request("POST", "/merchant/orders", orderForm, merchant, false, http.StatusSeeOther)
	order, err := s.QueryOrder(app.ID, "", "WEB-TEST")
	if err != nil || order.Amount != 1234 || order.Status != pay.Pending {
		t.Fatalf("unexpected new order: amount %d, status %s, error %v", order.Amount, order.Status, err)
	}

	detail := "/merchant/orders/" + order.ID
	request("GET", detail, nil, secondMerchant, false, http.StatusNotFound)
	foreignList := request("GET", "/merchant/orders?appId="+app.ID, nil, secondMerchant, false, http.StatusOK)
	if strings.Contains(foreignList.Body.String(), "WEB-TEST") {
		t.Fatal("merchant order listing returned a different application's order")
	}
	simulate := "/manager/orders/" + order.ID + "/simulate"
	request("POST", simulate, url.Values{"appId": {app.ID}, "channelToken": {"test-operator"}}, admin, false, http.StatusUnauthorized)
	request("POST", simulate, url.Values{"appId": {app.ID}, "channelToken": {"test-channel"}}, admin, false, http.StatusSeeOther)

	request("POST", detail+"/refund", url.Values{"mchRefundNo": {"WEB-REFUND"}, "amount": {"12.34"}}, merchant, false, http.StatusSeeOther)
	refund, err := s.QueryRefund(app.ID, "", "WEB-REFUND")
	if err != nil {
		t.Fatal(err)
	}
	request("POST", "/manager/refunds/"+refund.ID+"/simulate",
		url.Values{"appId": {app.ID}, "channelToken": {"test-channel"}, "result": {"succeeded"}}, admin, false, http.StatusSeeOther)
	detailPage := request("GET", detail, nil, merchant, false, http.StatusOK)
	if !strings.Contains(detailPage.Body.String(), "已全额退款") {
		t.Fatal("order detail did not show the completed refund")
	}

	deliveries := request("GET", "/merchant/deliveries", nil, merchant, false, http.StatusOK)
	if !strings.Contains(deliveries.Body.String(), refund.ID+"-REFUND_SUCCEEDED") {
		t.Fatal("merchant could not see the refund notification")
	}
	foreignDeliveries := request("GET", "/merchant/deliveries?appId="+app.ID, nil, secondMerchant, false, http.StatusOK)
	if strings.Contains(foreignDeliveries.Body.String(), refund.ID) {
		t.Fatal("merchant notification listing returned a different application's event")
	}
}

func TestPayerCheckoutUsesScopedOrder(t *testing.T) {
	store, err := pay.Open(filepath.Join(t.TempDir(), "payments.json"))
	if err != nil {
		t.Fatal(err)
	}
	service := pay.NewService(store, true)
	if _, err := service.CreateMerchant("M1", "收银台测试商户"); err != nil {
		t.Fatal(err)
	}
	app, err := service.CreateApp("M1", "APP1", "门店", true)
	if err != nil {
		t.Fatal(err)
	}
	other, err := service.CreateApp("M1", "APP2", "另一门店", false)
	if err != nil {
		t.Fatal(err)
	}
	order, err := service.CreateOrder(app, pay.CreateOrder{MerchantOrderNo: "C1", Subject: "模拟购物", Amount: 1234})
	if err != nil {
		t.Fatal(err)
	}
	handler := New(service, "test-operator", "test-channel", slog.New(slog.NewTextHandler(io.Discard, nil)))
	call := func(method, path string, form url.Values, cookie *http.Cookie, status int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(form.Encode()))
		if form != nil {
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s returned %d, want %d", method, path, w.Code, status)
		}
		return w
	}
	merchantCookie := func(a pay.App) *http.Cookie {
		t.Helper()
		return call("POST", "/merchant/login", url.Values{"appId": {a.ID}, "credential": {a.Secret}},
			nil, http.StatusSeeOther).Result().Cookies()[0]
	}

	issue := "/merchant/orders/" + order.ID + "/checkout"
	call("POST", issue, nil, nil, http.StatusSeeOther)
	call("POST", issue, nil, merchantCookie(other), http.StatusNotFound)
	linkPage := call("POST", issue, nil, merchantCookie(app), http.StatusOK)
	href := regexp.MustCompile(`href="(/checkout/[^"]+)"`).FindStringSubmatch(linkPage.Body.String())
	if len(href) != 2 {
		t.Fatal("merchant did not receive a checkout link")
	}
	path := href[1]
	checkout := call("GET", path, nil, nil, http.StatusOK)
	for _, label := range []string{"收银台测试商户", "模拟购物", "¥12.34", "模拟付款"} {
		if !strings.Contains(checkout.Body.String(), label) {
			t.Errorf("checkout page omitted %q", label)
		}
	}
	if checkout.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatal("checkout link may be sent as a referrer")
	}
	state, err := service.QueryOrder(app.ID, order.ID, "")
	if err != nil || state.Status != pay.Pending {
		t.Fatalf("opening a checkout changed the order, status %s, error %v", state.Status, err)
	}

	call("POST", strings.Replace(path, app.ID, other.ID, 1), nil, nil, http.StatusNotFound)
	expired := strconv.FormatInt(time.Now().Add(-time.Minute).Unix(), 10)
	expiredProof := sign.CheckoutLink("test-channel", app.ID, order.ID, expired)
	expiredPath := "/checkout/" + strings.Join([]string{app.ID, order.ID, expired, expiredProof}, ".")
	call("POST", expiredPath, nil, nil, http.StatusGone)
	call("POST", path, nil, nil, http.StatusSeeOther)
	call("POST", path, nil, nil, http.StatusSeeOther)
	paid := call("GET", path, nil, nil, http.StatusOK)
	if !strings.Contains(paid.Body.String(), "模拟付款成功") {
		t.Fatal("payer did not see the result")
	}

	state, err = service.QueryOrder(app.ID, order.ID, "")
	if err != nil || state.Status != pay.Paid || state.Amount != 1234 {
		t.Fatalf("unexpected paid order, status %s, amount %d, error %v", state.Status, state.Amount, err)
	}
	delivery, err := service.ListDeliveries(pay.ConsoleFilter{AppID: app.ID})
	if err != nil || delivery.Total != 1 {
		t.Fatalf("payment produced %d notifications, error %v", delivery.Total, err)
	}
	call("POST", issue, nil, merchantCookie(app), http.StatusConflict)
}
