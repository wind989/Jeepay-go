package httpapi

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"jeepay-go/internal/pay"
	"jeepay-go/internal/sign"
)

const checkoutLifetime = 30 * time.Minute

var errCheckoutExpired = errors.New("checkout link expired")

type checkoutView struct {
	Title, Problem string
	MerchantName   string
	Order          pay.Order
}

func (c *browserConsole) issueCheckout(w http.ResponseWriter, r *http.Request, user consoleUser) {
	id := r.PathValue("id")
	back := "/merchant/orders/" + url.PathEscape(id)
	order, err := c.api.service.WithContext(r.Context()).QueryOrder(user.App.ID, id, "")
	if err != nil {
		c.showError(w, user, err, "/merchant/orders")
		return
	}
	if order.Status != pay.Pending || order.WayCode != pay.MockWay || c.channelToken == "" {
		c.showError(w, user, pay.ErrState, back)
		return
	}

	expires := time.Now().Add(checkoutLifetime)
	expiry := strconv.FormatInt(expires.Unix(), 10)
	proof := sign.CheckoutLink(c.channelToken, order.AppID, order.ID, expiry)
	path := "/checkout/" + strings.Join([]string{order.AppID, order.ID, expiry, proof}, ".")
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	link := url.URL{Scheme: scheme, Host: r.Host, Path: path}
	view := c.page(user, "order", "订单详情")
	view.Order, view.CheckoutPath, view.CheckoutURL = order, path, link.String()
	view.CheckoutExpires = expires
	c.render(w, http.StatusOK, view)
}

func (c *browserConsole) checkout(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	appID, orderID, err := checkCheckoutLink(c.channelToken, token, time.Now())
	if err != nil {
		c.checkoutError(w, err)
		return
	}
	service := c.api.service.WithContext(r.Context())
	order, err := service.QueryOrder(appID, orderID, "")
	if err != nil {
		c.checkoutError(w, err)
		return
	}
	if order.WayCode != pay.MockWay {
		c.checkoutError(w, pay.ErrNotFound)
		return
	}

	if r.Method == http.MethodPost {
		if order.Status == pay.Pending {
			_, err := service.ConfirmPayment(pay.ChannelPayment{
				OrderID: order.ID, ChannelOrderID: order.ChannelOrderID, Amount: order.Amount, Currency: order.Currency,
			})
			if err != nil && !errors.Is(err, pay.ErrState) {
				c.checkoutError(w, err)
				return
			}
		}
		// Render the latest state after a payment or a concurrent order update.
		http.Redirect(w, r, "/checkout/"+token, http.StatusSeeOther)
		return
	}
	merchant, err := service.FindMerchant(order.MerchantID)
	if err != nil {
		c.checkoutError(w, err)
		return
	}
	c.renderHTML(w, http.StatusOK, "checkout.html", checkoutView{
		Title: "付款收银台", MerchantName: merchant.Name, Order: order,
	})
}

func checkCheckoutLink(key, token string, now time.Time) (appID, orderID string, err error) {
	parts := strings.SplitN(token, ".", 4)
	if key == "" || len(parts) != 4 || !pay.ValidID(parts[0]) || !pay.ValidID(parts[1]) {
		return "", "", pay.ErrNotFound
	}
	expires, err := strconv.ParseInt(parts[2], 10, 64)
	expected := sign.CheckoutLink(key, parts[0], parts[1], parts[2])
	if err != nil || !sign.Equal(expected, parts[3]) {
		return "", "", pay.ErrNotFound
	}
	if expires <= now.Unix() {
		return "", "", errCheckoutExpired
	}
	return parts[0], parts[1], nil
}

func (c *browserConsole) checkoutError(w http.ResponseWriter, err error) {
	view := checkoutView{Title: "付款收银台"}
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, errCheckoutExpired):
		status, view.Problem = http.StatusGone, "付款链接已过期，请联系商户获取新链接。"
	case errors.Is(err, pay.ErrNotFound):
		status, view.Problem = http.StatusNotFound, "付款链接无效，请联系商户核对。"
	default:
		c.api.logger.Error("checkout request failed", "error", err)
		view.Problem = "暂时无法处理，请稍后重试。"
	}
	c.renderHTML(w, status, "checkout.html", view)
}
