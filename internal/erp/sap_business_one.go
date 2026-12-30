package erp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// businessOne reads SAP Business One through its Service Layer, version 2 (OData 4).
// https://help.sap.com/doc/fc2f5477516c404c8bf9ad1315a17238/10.0/en-US/Working_with_SAP_Business_One_Service_Layer.pdf
type businessOne struct {
	conn
	cookie string
	items  []b1Item
	loaded bool
}

type b1Item struct {
	ItemCode, ItemName, BarCode, Valid, Frozen string
	QuantityOnStock                            float64
	ItemWarehouseInfoCollection                []struct {
		WarehouseCode string
		InStock       float64
	}
}

type b1Order struct {
	DocEntry, DocNum int
	Confirmed        string
	DocumentLines    []struct {
		ItemCode, LineStatus, WarehouseCode string
		RemainingOpenInventoryQuantity      float64
	}
}

const b1Path = "/b1s/v2"

func (b *businessOne) signIn(ctx context.Context) error {
	if b.cookie != "" {
		return nil
	}
	body, err := json.Marshal(map[string]string{"CompanyDB": b.Company, "UserName": b.Username, "Password": b.Password})
	if err != nil {
		return err
	}
	res, err := b.do(ctx, "POST", b1Path+"/Login", nil, http.Header{"Content-Type": {"application/json"}}, strings.NewReader(string(body)), nil)
	if err != nil {
		return err
	}
	var cookies []string
	for _, c := range res.Cookies() {
		if c.Name == "B1SESSION" || c.Name == "ROUTEID" {
			cookies = append(cookies, c.Name+"="+c.Value)
		}
	}
	b.cookie = strings.Join(cookies, "; ")
	return nil
}

// Close ends the session, which would otherwise stay open for 30 minutes.
func (b *businessOne) Close() error {
	if b.cookie == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := b.do(ctx, "POST", b1Path+"/Logout", nil, http.Header{"Cookie": {b.cookie}}, nil, nil)
	return err
}

func (b *businessOne) list(ctx context.Context, entity, selected, filter, key string, pageSize int, into any) error {
	if err := b.signIn(ctx); err != nil {
		return err
	}
	_, err := b.do(ctx, "GET", b1Path+"/"+entity, url.Values{"$select": {selected}, "$filter": {filter}, "$orderby": {key}},
		http.Header{"Cookie": {b.cookie}, "Prefer": {"odata.maxpagesize=" + strconv.Itoa(pageSize)}}, nil, into)
	return err
}

func (b *businessOne) load(ctx context.Context) (err error) {
	if b.loaded {
		return nil
	}
	selected := "ItemCode,ItemName,BarCode,Valid,Frozen,QuantityOnStock"
	if b.Site != "" {
		selected += ",ItemWarehouseInfoCollection"
	}
	b.items, err = readAll(&b.conn, func(after string) ([]b1Item, error) {
		filter := "InventoryItem eq 'tYES'"
		if after != "" {
			filter += " and ItemCode gt " + quote(after)
		}
		var page struct{ Value []b1Item }
		err := b.list(ctx, "Items", selected, filter, "ItemCode", 200, &page)
		return page.Value, err
	}, func(i b1Item) string { return i.ItemCode })
	b.loaded = err == nil
	return err
}

func (b *businessOne) Products(ctx context.Context) ([]Product, error) {
	if err := b.load(ctx); err != nil {
		return nil, err
	}
	products := []Product{}
	for _, i := range b.items {
		products = append(products, Product{
			ErpID: i.ItemCode, SKU: i.ItemCode, Name: productName(i.ItemName, i.ItemCode), Barcode: optional(i.BarCode),
			Active: i.Valid != "tNO" && i.Frozen != "tYES",
		})
	}
	return products, nil
}

func (b *businessOne) Stock(ctx context.Context) ([]Stock, error) {
	if err := b.load(ctx); err != nil {
		return nil, err
	}
	stock := []Stock{}
	for _, i := range b.items {
		if b.Site == "" {
			stock = append(stock, Stock{ErpID: i.ItemCode, Units: stockUnits(i.QuantityOnStock)})
			continue
		}
		for _, w := range i.ItemWarehouseInfoCollection {
			if w.WarehouseCode == b.Site {
				stock = append(stock, Stock{ErpID: i.ItemCode, Units: stockUnits(w.InStock)})
				break
			}
		}
	}
	return stock, nil
}

// Orders returns the approved orders with something left to deliver.
func (b *businessOne) Orders(ctx context.Context) ([]Order, error) {
	if err := b.load(ctx); err != nil {
		return nil, err
	}
	orders, err := readAll(&b.conn, func(after int) ([]b1Order, error) {
		var page struct{ Value []b1Order }
		err := b.list(ctx, "Orders", "DocEntry,DocNum,Confirmed,DocumentLines",
			"DocumentStatus eq 'bost_Open' and DocEntry gt "+strconv.Itoa(after), "DocEntry", 50, &page)
		return page.Value, err
	}, func(o b1Order) int { return o.DocEntry })
	if err != nil {
		return nil, err
	}
	stocked := map[string]bool{}
	for _, i := range b.items {
		stocked[i.ItemCode] = true
	}
	var list orderList
	for _, o := range orders {
		if o.Confirmed == "tNO" {
			continue
		}
		for _, l := range o.DocumentLines {
			// Services and other items without stock need no picking. During a check, only some items are known.
			if l.LineStatus != "bost_Open" || b.Site != "" && l.WarehouseCode != b.Site || !stocked[l.ItemCode] {
				continue
			}
			list.add(strconv.Itoa(o.DocEntry), strconv.Itoa(o.DocNum), l.ItemCode, l.RemainingOpenInventoryQuantity, true)
		}
	}
	return list.finish(ctx, b.Provider), nil
}
