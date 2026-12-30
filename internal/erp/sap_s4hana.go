package erp

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// s4hana reads SAP S/4HANA through its published OData 2 services: API_PRODUCT_SRV,
// API_MATERIAL_STOCK_SRV and API_SALES_ORDER_SRV. https://api.sap.com
type s4hana struct {
	conn
	products []s4Product
	loaded   bool
}

type s4Product struct {
	Product, ProductStandardID, BaseUnit string
	IsMarkedForDeletion                  bool
	Descriptions                         struct {
		Results []struct{ Language, ProductDescription string }
	} `json:"to_Description"`
}

type s4Order struct {
	SalesOrder, DeliveryBlockReason string
	Items                           struct {
		Results []struct {
			Material, ProductionPlant, DeliveryStatus, SalesDocumentRjcnReason string
			RequestedQuantity                                                  float64 `json:",string"`
			RequestedQuantityUnit                                              string
		}
	} `json:"to_Item"`
}

func (s *s4hana) list(ctx context.Context, entity string, query url.Values, into any) error {
	header := http.Header{}
	if s.APIKey != "" {
		header.Set("APIKey", s.APIKey) // as SAP API Management expects it
	} else {
		r := http.Request{Header: header}
		r.SetBasicAuth(s.Username, s.Password)
	}
	query.Set("$format", "json")
	_, err := s.do(ctx, "GET", "/sap/opu/odata/sap/"+entity, query, header, nil, into)
	return err
}

func (s *s4hana) load(ctx context.Context) (err error) {
	if s.loaded {
		return nil
	}
	s.products, err = readAll(&s.conn, func(after string) ([]s4Product, error) {
		query := url.Values{
			"$select":  {"Product,ProductStandardID,BaseUnit,IsMarkedForDeletion,to_Description/Language,to_Description/ProductDescription"},
			"$expand":  {"to_Description"},
			"$orderby": {"Product"},
			"$top":     {"500"},
		}
		if after != "" {
			query.Set("$filter", "Product gt "+quote(after))
		}
		var page struct{ D struct{ Results []s4Product } }
		err := s.list(ctx, "API_PRODUCT_SRV/A_Product", query, &page)
		return page.D.Results, err
	}, func(p s4Product) string { return p.Product })
	s.loaded = err == nil
	return err
}

func (s *s4hana) Products(ctx context.Context) ([]Product, error) {
	if err := s.load(ctx); err != nil {
		return nil, err
	}
	products := []Product{}
	for _, p := range s.products {
		name, best := "", 0
		for _, d := range p.Descriptions.Results {
			rank := 1
			switch strings.ToUpper(d.Language) {
			case "PT":
				rank = 3
			case "EN":
				rank = 2
			}
			if rank > best {
				name, best = d.ProductDescription, rank
			}
		}
		products = append(products, Product{
			ErpID: p.Product, SKU: p.Product, Name: productName(name, p.Product), Barcode: optional(p.ProductStandardID),
			Active: !p.IsMarkedForDeletion,
		})
	}
	return products, nil
}

// Stock returns the unrestricted stock of the plant, without what belongs to a customer or supplier.
func (s *s4hana) Stock(ctx context.Context) ([]Stock, error) {
	type row struct {
		Material, InventorySpecialStockType string
		MatlWrhsStkQtyInMatlBaseUnit        float64 `json:",string"`
	}
	const size = 1000
	rows, err := readAllByNumber(&s.conn, size, func(skip int) ([]row, error) {
		var page struct{ D struct{ Results []row } }
		err := s.list(ctx, "API_MATERIAL_STOCK_SRV/A_MatlStkInAcctMod", url.Values{
			"$select":  {"Material,InventorySpecialStockType,MatlWrhsStkQtyInMatlBaseUnit"},
			"$filter":  {"Plant eq " + quote(s.Site) + " and InventoryStockType eq '01'"},
			"$orderby": {"Material,StorageLocation,Batch,Supplier,Customer,WBSElementInternalID,SDDocument,SDDocumentItem"},
			"$top":     {strconv.Itoa(size)},
			"$skip":    {strconv.Itoa(skip)},
		}, &page)
		return page.D.Results, err
	})
	if err != nil {
		return nil, err
	}
	var total totals
	for _, r := range rows {
		if r.InventorySpecialStockType == "" {
			total.add(r.Material, r.MatlWrhsStkQtyInMatlBaseUnit)
		}
	}
	return total.stock(), nil
}

// Orders returns the orders that are not blocked, with the lines of the plant that have no delivery yet.
// What is left of a line that was delivered in part is not in this service, so that line stays out.
func (s *s4hana) Orders(ctx context.Context) ([]Order, error) {
	if err := s.load(ctx); err != nil {
		return nil, err
	}
	orders, err := readAll(&s.conn, func(after string) ([]s4Order, error) {
		filter := "OverallSDProcessStatus ne 'C'"
		if after != "" {
			filter += " and SalesOrder gt " + quote(after)
		}
		var page struct{ D struct{ Results []s4Order } }
		err := s.list(ctx, "API_SALES_ORDER_SRV/A_SalesOrder", url.Values{
			"$select": {"SalesOrder,DeliveryBlockReason,to_Item/Material,to_Item/ProductionPlant,to_Item/DeliveryStatus," +
				"to_Item/SalesDocumentRjcnReason,to_Item/RequestedQuantity,to_Item/RequestedQuantityUnit"},
			"$expand":  {"to_Item"},
			"$filter":  {filter},
			"$orderby": {"SalesOrder"},
			"$top":     {"100"},
		}, &page)
		return page.D.Results, err
	}, func(o s4Order) string { return o.SalesOrder })
	if err != nil {
		return nil, err
	}
	unit := map[string]string{}
	for _, p := range s.products {
		unit[p.Product] = p.BaseUnit
	}
	var list orderList
	for _, o := range orders {
		if o.DeliveryBlockReason != "" {
			continue
		}
		for _, i := range o.Items.Results {
			// An empty delivery status is for lines that are never delivered, such as services.
			if i.DeliveryStatus != "A" || i.SalesDocumentRjcnReason != "" || i.ProductionPlant != s.Site {
				continue
			}
			list.add(o.SalesOrder, o.SalesOrder, i.Material, i.RequestedQuantity, i.RequestedQuantityUnit == unit[i.Material])
		}
	}
	return list.finish(ctx, s.Provider), nil
}

// totals adds up the stock of each product, in the order they came.
type totals struct {
	ids      []string
	quantity map[string]float64
}

func (t *totals) add(id string, quantity float64) {
	if t.quantity == nil {
		t.quantity = map[string]float64{}
	}
	if _, seen := t.quantity[id]; !seen {
		t.ids = append(t.ids, id)
	}
	t.quantity[id] += quantity
}

func (t *totals) stock() []Stock {
	stock := []Stock{}
	for _, id := range t.ids {
		stock = append(stock, Stock{ErpID: id, Units: stockUnits(t.quantity[id])})
	}
	return stock
}
