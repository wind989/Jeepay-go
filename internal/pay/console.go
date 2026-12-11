package pay

import (
	"cmp"
	"slices"
	"time"

	"gorm.io/gorm"
)

const ConsolePageSize = 20

type ConsoleFilter struct {
	Page       int
	Search     string
	MerchantID string
	AppID      string
	Status     Status
}

type Page[T any] struct {
	Items []T
	Total int64
}

func (f ConsoleFilter) offset() int {
	return (max(1, f.Page) - 1) * ConsolePageSize
}

type PublicApp struct {
	ID         string    `json:"appId"`
	MerchantID string    `json:"mchNo"`
	Name       string    `json:"name"`
	Notify     bool      `json:"notify"`
	CreatedAt  time.Time `json:"createdAt"`
}

func (app App) Public() PublicApp {
	return PublicApp{app.ID, app.MerchantID, app.Name, app.Notify, app.CreatedAt}
}

func (s *Service) NotifyEnabled() bool { return s.notifyEnabled }

func (s *Service) ListMerchants(filter ConsoleFilter) (Page[Merchant], error) {
	return readRecord(s, func(r records) (Page[Merchant], error) { return r.listMerchants(filter) })
}

func (s *Service) ListApps(filter ConsoleFilter) (Page[PublicApp], error) {
	return readRecord(s, func(r records) (Page[PublicApp], error) { return r.listApps(filter) })
}

func (s *Service) ListOrders(filter ConsoleFilter) (Page[Order], error) {
	return readRecord(s, func(r records) (Page[Order], error) { return r.listOrders(filter) })
}

func (s *Service) ListRefunds(filter ConsoleFilter) (Page[Refund], error) {
	return readRecord(s, func(r records) (Page[Refund], error) { return r.listRefunds(filter) })
}

func (s *Service) ListDeliveries(filter ConsoleFilter) (Page[Delivery], error) {
	return readRecord(s, func(r records) (Page[Delivery], error) { return r.listDeliveries(filter) })
}

func snapshotPage[T any](items map[string]T, filter ConsoleFilter, match func(T) bool, created func(T) time.Time) Page[T] {
	ids := make([]string, 0)
	for id, item := range items {
		if match(item) {
			ids = append(ids, id)
		}
	}
	slices.SortFunc(ids, func(a, b string) int {
		if order := created(items[b]).Compare(created(items[a])); order != 0 {
			return order
		}
		return cmp.Compare(b, a)
	})
	start := min(filter.offset(), len(ids))
	result := Page[T]{Total: int64(len(ids))}
	for _, id := range ids[start:min(start+ConsolePageSize, len(ids))] {
		result.Items = append(result.Items, items[id])
	}
	return result
}

func matches(wanted, actual string) bool { return wanted == "" || wanted == actual }

func (r *snapshotRecords) listMerchants(f ConsoleFilter) (Page[Merchant], error) {
	return snapshotPage(r.data.Merchants, f, func(m Merchant) bool {
		return matches(f.Search, m.ID) || f.Search == m.Name
	}, func(m Merchant) time.Time { return m.CreatedAt }), nil
}

func (r *snapshotRecords) listApps(f ConsoleFilter) (Page[PublicApp], error) {
	page := snapshotPage(r.data.Apps, f, func(a App) bool {
		return matches(f.MerchantID, a.MerchantID) && (matches(f.Search, a.ID) || f.Search == a.Name)
	}, func(a App) time.Time { return a.CreatedAt })
	result := Page[PublicApp]{Total: page.Total}
	for _, app := range page.Items {
		result.Items = append(result.Items, app.Public())
	}
	return result, nil
}

func (r *snapshotRecords) listOrders(f ConsoleFilter) (Page[Order], error) {
	return snapshotPage(r.data.Orders, f, func(o Order) bool {
		return matches(f.AppID, o.AppID) && matches(string(f.Status), string(o.Status)) &&
			(matches(f.Search, o.ID) || f.Search == o.MerchantOrderNo)
	}, func(o Order) time.Time { return o.CreatedAt }), nil
}

func (r *snapshotRecords) listRefunds(f ConsoleFilter) (Page[Refund], error) {
	return snapshotPage(r.data.Refunds, f, func(refund Refund) bool {
		return matches(f.AppID, refund.AppID) && matches(string(f.Status), string(refund.Status)) &&
			(matches(f.Search, refund.ID) || f.Search == refund.MerchantRefundNo || f.Search == refund.OrderID)
	}, func(refund Refund) time.Time { return refund.CreatedAt }), nil
}

func (r *snapshotRecords) listDeliveries(f ConsoleFilter) (Page[Delivery], error) {
	return snapshotPage(r.data.Deliveries, f, func(d Delivery) bool {
		return matches(f.AppID, d.Event.AppID) && matches(f.Search, d.Event.ID)
	}, func(d Delivery) time.Time { return d.Event.CreatedAt }), nil
}

func sqlPage[T any](q *gorm.DB, f ConsoleFilter, order string) (Page[T], error) {
	var result Page[T]
	if err := q.Count(&result.Total).Error; err != nil {
		return result, err
	}
	if int64(f.offset()) >= result.Total {
		return result, nil
	}
	err := q.Order(order).Offset(f.offset()).Limit(ConsolePageSize).Find(&result.Items).Error
	return result, err
}

const byCreated = "created_at DESC, id DESC"

func whereValue(q *gorm.DB, condition, value string) *gorm.DB {
	if value != "" {
		return q.Where(condition, value)
	}
	return q
}

func (r sqlRecords) listMerchants(f ConsoleFilter) (Page[Merchant], error) {
	q := r.db.Model(&Merchant{})
	if f.Search != "" {
		q = q.Where("id = ? OR name = ?", f.Search, f.Search)
	}
	return sqlPage[Merchant](q, f, byCreated)
}

func (r sqlRecords) listApps(f ConsoleFilter) (Page[PublicApp], error) {
	q := whereValue(r.db.Model(&App{}), "merchant_id = ?", f.MerchantID)
	if f.Search != "" {
		q = q.Where("id = ? OR name = ?", f.Search, f.Search)
	}
	return sqlPage[PublicApp](q.Select("id", "merchant_id", "name", "notify", "created_at"), f, byCreated)
}

func (r sqlRecords) listOrders(f ConsoleFilter) (Page[Order], error) {
	q := whereValue(r.db.Model(&Order{}), "app_id = ?", f.AppID)
	q = whereValue(q, "status = ?", string(f.Status))
	if f.Search != "" {
		q = q.Where("id = ? OR merchant_order_no = ?", f.Search, f.Search)
	}
	return sqlPage[Order](q, f, byCreated)
}

func (r sqlRecords) listRefunds(f ConsoleFilter) (Page[Refund], error) {
	q := whereValue(r.db.Model(&Refund{}), "app_id = ?", f.AppID)
	q = whereValue(q, "status = ?", string(f.Status))
	if f.Search != "" {
		q = q.Where("id = ? OR merchant_refund_no = ? OR order_id = ?", f.Search, f.Search, f.Search)
	}
	return sqlPage[Refund](q, f, byCreated)
}

func (r sqlRecords) listDeliveries(f ConsoleFilter) (Page[Delivery], error) {
	q := whereValue(r.db.Model(&outboxEvent{}), "JSON_UNQUOTE(JSON_EXTRACT(event, '$.appId')) = ?", f.AppID)
	q = whereValue(q, "id = ?", f.Search)
	page, err := sqlPage[outboxEvent](q, f, "JSON_UNQUOTE(JSON_EXTRACT(event, '$.createdAt')) DESC, id DESC")
	result := Page[Delivery]{Total: page.Total}
	for _, row := range page.Items {
		result.Items = append(result.Items, row.delivery())
	}
	return result, err
}
