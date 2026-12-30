package erp

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// protheus reads TOTVS Protheus through genericQuery, the query service of its framework, which every
// installation has. It needs a REST server with SECURITY=1.
// https://tdn.totvs.com/display/public/framework/GenericQuery
type protheus struct{ conn }

type protheusPage[T any] struct {
	Items []T
	// Fields that the user may not read. Protheus leaves them out of the items without an error.
	ProtectedDataFields, NivelFields []string
}

// protheusRows reads the rows of a table that match where, in the order of the key fields. The filters
// for the branch and for deleted rows are added by Protheus.
func protheusRows[T any, K comparable](ctx context.Context, p *protheus, table, fields, where string, order []string, key func(T) K, values func(K) []string) ([]T, error) {
	return readAll(&p.conn, func(after K) ([]T, error) {
		filter := where
		var start K
		if after != start {
			// (a > 1) OR (a = 1 AND b > 2) ...
			var later []string
			same := ""
			for i, value := range values(after) {
				field := table + "." + order[i]
				later = append(later, "("+same+field+" > "+quote(value)+")")
				same += field + " = " + quote(value) + " AND "
			}
			filter += " AND (" + strings.Join(later, " OR ") + ")"
		}
		header := http.Header{"Tenantid": {p.Company}}
		r := http.Request{Header: header}
		r.SetBasicAuth(p.Username, p.Password)
		var page protheusPage[T]
		_, err := p.do(ctx, "GET", "/api/framework/v1/genericQuery", url.Values{
			"tables": {table}, "fields": {fields}, "where": {filter}, "order": {strings.Join(order, ",")}, "page": {"1"}, "pageSize": {"500"},
		}, header, nil, &page)
		if err != nil {
			return nil, err
		}
		if hidden := append(page.ProtectedDataFields, page.NivelFields...); len(hidden) > 0 {
			return nil, fmt.Errorf("%w: the user cannot read %s", ErrNeedsAdministrator, strings.Join(hidden, ", "))
		}
		// If the service ignored the order, this way of paging would skip rows.
		previous := strings.Join(values(after), "\x00")
		for _, row := range page.Items {
			current := strings.Join(values(key(row)), "\x00")
			if current <= previous && after != start || current < previous {
				return nil, fmt.Errorf("%w: table %s did not come in order", ErrInvalidData, table)
			}
			previous = current
		}
		return page.Items, nil
	}, key)
}

func (p *protheus) Products(ctx context.Context) ([]Product, error) {
	type row struct{ B1_COD, B1_DESC, B1_CODBAR, B1_MSBLQL string }
	rows, err := protheusRows(ctx, p, "SB1", "b1_cod,b1_desc,b1_codbar,b1_msblql", "SB1.B1_COD <> ' '", []string{"B1_COD"},
		func(r row) string { return strings.TrimSpace(r.B1_COD) }, func(k string) []string { return []string{k} })
	if err != nil {
		return nil, err
	}
	products := []Product{}
	for _, r := range rows {
		code := strings.TrimSpace(r.B1_COD)
		products = append(products, Product{
			ErpID: code, SKU: code, Name: productName(r.B1_DESC, code), Barcode: optional(r.B1_CODBAR), Active: r.B1_MSBLQL != "1",
		})
	}
	return products, nil
}

func (p *protheus) Stock(ctx context.Context) ([]Stock, error) {
	type row struct {
		B2_COD  string
		B2_QATU float64
	}
	rows, err := protheusRows(ctx, p, "SB2", "b2_cod,b2_qatu", "SB2.B2_LOCAL = "+quote(p.Site), []string{"B2_COD"},
		func(r row) string { return strings.TrimSpace(r.B2_COD) }, func(k string) []string { return []string{k} })
	if err != nil {
		return nil, err
	}
	stock := []Stock{}
	for _, r := range rows {
		stock = append(stock, Stock{ErpID: strings.TrimSpace(r.B2_COD), Units: stockUnits(r.B2_QATU)})
	}
	return stock, nil
}

// Orders returns what SC9 has as released by credit and stock, and not invoiced yet.
func (p *protheus) Orders(ctx context.Context) ([]Order, error) {
	type row struct {
		C9_PEDIDO, C9_ITEM, C9_SEQUEN, C9_PRODUTO string
		C9_QTDLIB                                 float64
	}
	type key struct{ order, item, sequence string }
	rows, err := protheusRows(ctx, p, "SC9", "c9_pedido,c9_item,c9_sequen,c9_produto,c9_qtdlib",
		"SC9.C9_NFISCAL = ' ' AND SC9.C9_BLCRED = ' ' AND SC9.C9_BLEST = ' ' AND SC9.C9_LOCAL = "+quote(p.Site),
		[]string{"C9_PEDIDO", "C9_ITEM", "C9_SEQUEN"},
		func(r row) key { return key{r.C9_PEDIDO, r.C9_ITEM, r.C9_SEQUEN} },
		func(k key) []string { return []string{k.order, k.item, k.sequence} })
	if err != nil {
		return nil, err
	}
	var list orderList
	for _, r := range rows {
		number := strings.TrimSpace(r.C9_PEDIDO)
		list.add(number, number, strings.TrimSpace(r.C9_PRODUTO), r.C9_QTDLIB, true)
	}
	return list.finish(ctx, p.Provider), nil
}
