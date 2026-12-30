package erp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
)

// oracle reads Oracle Fusion Cloud SCM through its REST API.
// https://docs.oracle.com/en/cloud/saas/supply-chain-and-manufacturing/26b/fasrp/
type oracle struct {
	conn
	units  map[string]string // of measure, by item number
	stock  []Stock
	loaded bool
}

type oracleItem struct {
	ItemId                                       int64
	ItemNumber, ItemDescription, ItemStatusValue string
}

type oracleLine struct {
	ProductNumber, StatusCode, OrderedUOMCode, RequestedFulfillmentOrganizationCode string
	OrderedQuantity                                                                 float64
}

type oracleOrder struct {
	HeaderId    int64
	OrderNumber string
	OnHoldFlag  bool
	Lines       oracleLines
}

type oracleLines struct {
	Items   []oracleLine
	HasMore bool
}

// UnmarshalJSON also accepts a plain list, as older versions of the framework send it.
func (l *oracleLines) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '[' {
		return json.Unmarshal(b, &l.Items)
	}
	type plain oracleLines
	return json.Unmarshal(b, (*plain)(l))
}

func (o *oracle) list(ctx context.Context, resource string, query url.Values, into any) error {
	header := http.Header{"Rest-Framework-Version": {"4"}} // filters by attributes of the lines need it
	r := http.Request{Header: header}
	r.SetBasicAuth(o.Username, o.Password)
	query.Set("onlyData", "true")
	_, err := o.do(ctx, "GET", "/fscmRestApi/resources/11.13.18.05/"+resource, query, header, nil, into)
	return err
}

// Products has no barcodes: Oracle keeps them apart from the items.
func (o *oracle) Products(ctx context.Context) ([]Product, error) {
	items, err := readAll(&o.conn, func(after int64) ([]oracleItem, error) {
		var page struct{ Items []oracleItem }
		err := o.list(ctx, "itemsV2", url.Values{
			"q":       {"OrganizationCode=" + quote(o.Site) + " and InventoryItemFlag=true and ItemId>" + strconv.FormatInt(after, 10)},
			"fields":  {"ItemId,ItemNumber,ItemDescription,ItemStatusValue"},
			"orderBy": {"ItemId"},
			"limit":   {"500"},
		}, &page)
		return page.Items, err
	}, func(i oracleItem) int64 { return i.ItemId })
	if err != nil {
		return nil, err
	}
	products := []Product{}
	for _, i := range items {
		products = append(products, Product{
			ErpID: strconv.FormatInt(i.ItemId, 10), SKU: i.ItemNumber, Name: productName(i.ItemDescription, i.ItemNumber),
			Active: i.ItemStatusValue == "Active",
		})
	}
	return products, nil
}

func (o *oracle) Stock(ctx context.Context) ([]Stock, error) {
	if o.loaded {
		return o.stock, nil
	}
	type row struct {
		InventoryItemId                          int64
		ItemNumber, PrimaryUOMCode, SummaryLevel string
		PrimaryQuantity                          float64
	}
	const size = 500
	rows, err := readAllByNumber(&o.conn, size, func(skip int) ([]row, error) {
		var page struct{ Items []row }
		err := o.list(ctx, "inventoryOnhandBalances", url.Values{
			"q":       {"OrganizationCode=" + quote(o.Site)},
			"fields":  {"InventoryItemId,ItemNumber,PrimaryUOMCode,SummaryLevel,PrimaryQuantity"},
			"orderBy": {"InventoryItemId"},
			"limit":   {strconv.Itoa(size)},
			"offset":  {strconv.Itoa(skip)},
		}, &page)
		return page.Items, err
	})
	if err != nil {
		return nil, err
	}
	// Each level of detail adds up to the same total, so the levels must not be added together.
	levels := map[string]*totals{}
	o.units = map[string]string{}
	for _, r := range rows {
		if levels[r.SummaryLevel] == nil {
			levels[r.SummaryLevel] = &totals{}
		}
		levels[r.SummaryLevel].add(strconv.FormatInt(r.InventoryItemId, 10), r.PrimaryQuantity)
		o.units[r.ItemNumber] = r.PrimaryUOMCode
	}
	var all totals
	for _, level := range levels {
		for _, id := range level.ids {
			if before := all.quantity[id]; level.quantity[id] > before {
				all.add(id, level.quantity[id]-before)
			} else {
				all.add(id, 0)
			}
		}
	}
	o.stock, o.loaded = all.stock(), true
	return o.stock, nil
}

// Orders returns the lines that wait for shipping from this organization.
func (o *oracle) Orders(ctx context.Context) ([]Order, error) {
	if _, err := o.Stock(ctx); err != nil {
		return nil, err
	}
	const lineFields = "ProductNumber,OrderedQuantity,OrderedUOMCode,StatusCode,RequestedFulfillmentOrganizationCode"
	orders, err := readAll(&o.conn, func(after int64) ([]oracleOrder, error) {
		var page struct{ Items []oracleOrder }
		err := o.list(ctx, "salesOrdersForOrderHub", url.Values{
			"q":       {"lines.StatusCode='AWAIT_SHIP' and OpenFlag=true and HeaderId>" + strconv.FormatInt(after, 10)},
			"fields":  {"HeaderId,OrderNumber,OnHoldFlag;lines:" + lineFields},
			"orderBy": {"HeaderId"},
			"limit":   {"100"},
		}, &page)
		return page.Items, err
	}, func(order oracleOrder) int64 { return order.HeaderId })
	if err != nil {
		return nil, err
	}
	var list orderList
	for _, order := range orders {
		if order.OnHoldFlag {
			continue
		}
		id := strconv.FormatInt(order.HeaderId, 10)
		lines := order.Lines.Items
		if order.Lines.HasMore {
			const size = 500
			lines, err = readAllByNumber(&o.conn, size, func(skip int) ([]oracleLine, error) {
				var page oracleLines
				err := o.list(ctx, "salesOrdersForOrderHub/"+id+"/child/lines", url.Values{
					"fields": {lineFields}, "orderBy": {"LineId"}, "limit": {strconv.Itoa(size)}, "offset": {strconv.Itoa(skip)},
				}, &page)
				return page.Items, err
			})
			if err != nil {
				return nil, err
			}
		}
		for _, l := range lines {
			if l.StatusCode != "AWAIT_SHIP" || l.RequestedFulfillmentOrganizationCode != o.Site {
				continue
			}
			unit, known := o.units[l.ProductNumber]
			list.add(id, order.OrderNumber, l.ProductNumber, l.OrderedQuantity, !known || unit == l.OrderedUOMCode)
		}
	}
	return list.finish(ctx, o.Provider), nil
}
