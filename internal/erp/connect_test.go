package erp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// These servers answer as the documentation of each ERP shows. Only S/4HANA was also tried on a real
// one, the public test system of SAP.
func TestMain(m *testing.M) {
	retryAfter = []time.Duration{0, 0}
	os.Exit(m.Run())
}

func start(t *testing.T, s Settings, handler http.HandlerFunc) (Settings, *http.Client) {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	client := NewClient()
	client.Transport = server.Client().Transport // the one of NewClient refuses this address
	s.BaseURL = server.URL
	return s, client
}

func read(t *testing.T, s Settings, client *http.Client) string {
	t.Helper()
	source, err := New(s, client)
	if err != nil {
		t.Fatal(err)
	}
	products, err := source.Products(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	stock, err := source.Stock(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	orders, err := source.Orders(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if c, ok := source.(io.Closer); ok {
		if err := c.Close(); err != nil {
			t.Error(err)
		}
	}
	slices.SortFunc(stock, func(a, b Stock) int { return strings.Compare(a.ErpID, b.ErpID) })
	all, err := json.Marshal([]any{products, stock, orders})
	if err != nil {
		t.Fatal(err)
	}
	return string(all)
}

func compact(text string) string { return strings.NewReplacer("\n", "", "\t", "").Replace(text) }

func want(t *testing.T, got, expected string) {
	t.Helper()
	if expected = compact(expected); got != expected {
		t.Errorf("got  %s\nwant %s", got, expected)
	}
}

func TestSAPBusinessOne(t *testing.T) {
	open := 0
	s, client := start(t, Settings{Provider: SAPBusinessOne, Company: "SBO", Site: "01", Credentials: Credentials{Username: "u", Password: "p"}},
		func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/b1s/v2/Login" {
				var body map[string]string
				if json.NewDecoder(r.Body).Decode(&body) != nil || body["CompanyDB"] != "SBO" || body["UserName"] != "u" || body["Password"] != "p" {
					t.Errorf("login = %v", body)
				}
				open++
				http.SetCookie(w, &http.Cookie{Name: "B1SESSION", Value: "s1"})
				http.SetCookie(w, &http.Cookie{Name: "ROUTEID", Value: ".node1"})
				return
			}
			if got := r.Header.Get("Cookie"); got != "B1SESSION=s1; ROUTEID=.node1" {
				t.Errorf("%s: cookie = %q", r.URL.Path, got)
			}
			filter := r.FormValue("$filter")
			switch r.URL.Path {
			case "/b1s/v2/Logout":
				open--
				w.WriteHeader(204)
			case "/b1s/v2/Items":
				switch {
				case strings.HasSuffix(filter, "ItemCode gt 'B''2'"):
					io.WriteString(w, `{"value": []}`)
				case strings.HasSuffix(filter, "ItemCode gt 'A1'"):
					io.WriteString(w, `{"value": [{"ItemCode": "B'2", "ItemName": null, "BarCode": null, "Valid": "tYES", "Frozen": "tYES", "ItemWarehouseInfoCollection": [{"WarehouseCode": "01", "InStock": -3}]}]}`)
				default:
					io.WriteString(w, `{"value": [{"ItemCode": "A1", "ItemName": "Calça", "BarCode": "789", "Valid": "tYES", "Frozen": "tNO", "QuantityOnStock": 99, "ItemWarehouseInfoCollection": [{"WarehouseCode": "02", "InStock": 90}, {"WarehouseCode": "01", "InStock": 9.5}]}]}`)
				}
			case "/b1s/v2/Orders":
				if !strings.HasSuffix(filter, "DocEntry gt 0") {
					io.WriteString(w, `{"value": []}`)
					return
				}
				io.WriteString(w, `{"value": [
					{"DocEntry": 7, "DocNum": 188, "Confirmed": "tYES", "DocumentLines": [
						{"ItemCode": "A1", "LineStatus": "bost_Open", "WarehouseCode": "01", "RemainingOpenInventoryQuantity": 4.0},
						{"ItemCode": "A1", "LineStatus": "bost_Close", "WarehouseCode": "01", "RemainingOpenInventoryQuantity": 1.0},
						{"ItemCode": "A1", "LineStatus": "bost_Open", "WarehouseCode": "02", "RemainingOpenInventoryQuantity": 1.0},
						{"ItemCode": "FREIGHT", "LineStatus": "bost_Open", "WarehouseCode": "01", "RemainingOpenInventoryQuantity": 1.0}]},
					{"DocEntry": 8, "DocNum": 189, "Confirmed": "tNO", "DocumentLines": [{"ItemCode": "A1", "LineStatus": "bost_Open", "WarehouseCode": "01", "RemainingOpenInventoryQuantity": 1}]},
					{"DocEntry": 9, "DocNum": 190, "Confirmed": "tYES", "DocumentLines": [
						{"ItemCode": "A1", "LineStatus": "bost_Open", "WarehouseCode": "01", "RemainingOpenInventoryQuantity": 1},
						{"ItemCode": "A1", "LineStatus": "bost_Open", "WarehouseCode": "01", "RemainingOpenInventoryQuantity": 1.5}]}]}`)
			default:
				t.Errorf("unexpected %s", r.URL.Path)
			}
		})
	want(t, read(t, s, client), `[[
		{"erpId":"A1","sku":"A1","name":"Calça","barcode":"789","photoUrl":null,"active":true},
		{"erpId":"B'2","sku":"B'2","name":"B'2","barcode":null,"photoUrl":null,"active":false}],
		[{"erpId":"A1","units":9},{"erpId":"B'2","units":0}],
		[{"erpId":"7","number":"188","cancelled":false,"lines":[{"sku":"A1","units":4}]}]]`)
	if open != 0 {
		t.Errorf("%d sessions stay open", open)
	}
}

func TestSAPS4HANA(t *testing.T) {
	s, client := start(t, Settings{Provider: SAPS4HANA, Site: "1010", Credentials: Credentials{APIKey: "key"}},
		func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("APIKey") != "key" || r.Header.Get("Authorization") != "" {
				t.Errorf("headers = %v", r.Header)
			}
			filter := r.FormValue("$filter")
			switch strings.TrimPrefix(r.URL.Path, "/sap/opu/odata/sap/") {
			case "API_PRODUCT_SRV/A_Product":
				if filter != "" {
					io.WriteString(w, `{"d": {"results": []}}`)
					return
				}
				io.WriteString(w, `{"d": {"results": [
					{"Product": "TG11", "ProductStandardID": "789", "BaseUnit": "PC", "IsMarkedForDeletion": false, "to_Description": {"results": [
						{"Language": "DE", "ProductDescription": "Hose"}, {"Language": "PT", "ProductDescription": "Calça"}, {"Language": "EN", "ProductDescription": "Trousers"}]}},
					{"Product": "TG12", "ProductStandardID": "", "BaseUnit": "PC", "IsMarkedForDeletion": true, "to_Description": {"results": []}}]}}`)
			case "API_MATERIAL_STOCK_SRV/A_MatlStkInAcctMod":
				if filter != "Plant eq '1010' and InventoryStockType eq '01'" {
					t.Errorf("stock filter = %q", filter)
				}
				io.WriteString(w, `{"d": {"results": [
					{"Material": "TG11", "InventorySpecialStockType": "", "MatlWrhsStkQtyInMatlBaseUnit": "10"},
					{"Material": "TG11", "InventorySpecialStockType": "", "MatlWrhsStkQtyInMatlBaseUnit": "2.500"},
					{"Material": "TG11", "InventorySpecialStockType": "K", "MatlWrhsStkQtyInMatlBaseUnit": "100"}]}}`)
			case "API_SALES_ORDER_SRV/A_SalesOrderItem":
				const open = "ProductionPlant eq '1010' and DeliveryStatus eq 'A' and SalesDocumentRjcnReason eq ''"
				if filter != open {
					if filter != open+" and (SalesOrder gt '4' or (SalesOrder eq '4' and SalesOrderItem gt '10'))" {
						t.Errorf("order filter = %q", filter)
					}
					io.WriteString(w, `{"d": {"results": []}}`)
					return
				}
				io.WriteString(w, `{"d": {"results": [
					{"SalesOrder": "1", "SalesOrderItem": "10", "Material": "TG11", "RequestedQuantity": "3", "RequestedQuantityUnit": "PC", "to_SalesOrder": {"DeliveryBlockReason": ""}},
					{"SalesOrder": "1", "SalesOrderItem": "20", "Material": "TG11", "RequestedQuantity": "2", "RequestedQuantityUnit": "PC", "to_SalesOrder": {"DeliveryBlockReason": ""}},
					{"SalesOrder": "2", "SalesOrderItem": "10", "Material": "TG11", "RequestedQuantity": "3", "RequestedQuantityUnit": "PC", "to_SalesOrder": {"DeliveryBlockReason": "01"}},
					{"SalesOrder": "4", "SalesOrderItem": "10", "Material": "TG11", "RequestedQuantity": "3", "RequestedQuantityUnit": "KAR", "to_SalesOrder": {"DeliveryBlockReason": ""}}]}}`)
			default:
				t.Errorf("unexpected %s", r.URL.Path)
			}
		})
	want(t, read(t, s, client), `[[
		{"erpId":"TG11","sku":"TG11","name":"Calça","barcode":"789","photoUrl":null,"active":true},
		{"erpId":"TG12","sku":"TG12","name":"TG12","barcode":null,"photoUrl":null,"active":false}],
		[{"erpId":"TG11","units":12}],
		[{"erpId":"1","number":"1","cancelled":false,"lines":[{"sku":"TG11","units":3},{"sku":"TG11","units":2}]}]]`)
}

func TestProtheus(t *testing.T) {
	hidden := ""
	unordered := false
	s, client := start(t, Settings{Provider: Protheus, Company: "01,0101", Site: "01", Credentials: Credentials{Username: "u", Password: "p"}},
		func(w http.ResponseWriter, r *http.Request) {
			user, password, _ := r.BasicAuth()
			if r.URL.Path != "/api/framework/v1/genericQuery" || r.Header.Get("tenantId") != "01,0101" || user != "u" || password != "p" || strings.Contains(r.URL.RawQuery, "+") {
				t.Errorf("request = %s %v", r.URL, r.Header)
			}
			items := ""
			switch where := r.FormValue("where"); r.FormValue("tables") {
			case "SB1":
				if !strings.Contains(where, " > ") {
					items = `{"b1_cod": "A1   ", "b1_desc": "Calça  ", "b1_codbar": "789 ", "b1_msblql": "2"}, {"b1_cod": "A2", "b1_desc": "", "b1_codbar": "", "b1_msblql": "1"}`
				}
				if unordered {
					items = `{"b1_cod": "B"}, {"b1_cod": "A"}`
				}
			case "SB2":
				if where == "SB2.B2_LOCAL = '01'" {
					items = `{"b2_cod": "A1", "b2_qatu": 12.0}, {"b2_cod": "A2", "b2_qatu": -1}`
				}
			case "SC9":
				if !strings.Contains(where, " > ") {
					items = `{"c9_pedido": "000001", "c9_item": "01", "c9_sequen": "01", "c9_produto": "A1", "c9_qtdlib": 2},
						{"c9_pedido": "000001", "c9_item": "02", "c9_sequen": "01", "c9_produto": "A2", "c9_qtdlib": 1}`
				} else if !strings.HasSuffix(where, "AND ((SC9.C9_PEDIDO > '000001') OR (SC9.C9_PEDIDO = '000001' AND SC9.C9_ITEM > '02') OR (SC9.C9_PEDIDO = '000001' AND SC9.C9_ITEM = '02' AND SC9.C9_SEQUEN > '01'))") {
					t.Errorf("where = %s", where)
				}
			}
			io.WriteString(w, `{"items": [`+items+`], "protectedDataFields": [`+hidden+`], "nivelFields": [], "hasNext": false}`)
		})
	want(t, read(t, s, client), `[[
		{"erpId":"A1","sku":"A1","name":"Calça","barcode":"789","photoUrl":null,"active":true},
		{"erpId":"A2","sku":"A2","name":"A2","barcode":null,"photoUrl":null,"active":false}],
		[{"erpId":"A1","units":12},{"erpId":"A2","units":0}],
		[{"erpId":"000001","number":"000001","cancelled":false,"lines":[{"sku":"A1","units":2},{"sku":"A2","units":1}]}]]`)

	unordered = true
	if err := Check(t.Context(), s, client); !errors.Is(err, ErrInvalidData) {
		t.Errorf("rows out of order: %v", err)
	}
	unordered, hidden = false, `"B1_COD"`
	if err := Check(t.Context(), s, client); !errors.Is(err, ErrNeedsAdministrator) {
		t.Errorf("hidden field: %v", err)
	}
}

func TestOracleFusion(t *testing.T) {
	s, client := start(t, Settings{Provider: OracleFusion, Site: "M1", Credentials: Credentials{Username: "u", Password: "p"}},
		func(w http.ResponseWriter, r *http.Request) {
			if user, _, _ := r.BasicAuth(); user != "u" || r.Header.Get("REST-Framework-Version") != "4" {
				t.Errorf("headers = %v", r.Header)
			}
			q := r.FormValue("q")
			switch strings.TrimPrefix(r.URL.Path, "/fscmRestApi/resources/11.13.18.05/") {
			case "itemsV2":
				if !strings.HasSuffix(q, "ItemId>0") {
					io.WriteString(w, `{"items": []}`)
					return
				}
				io.WriteString(w, `{"items": [
					{"ItemId": 300100176698433, "ItemNumber": "AS1", "ItemDescription": "Calça", "ItemStatusValue": "Active"},
					{"ItemId": 300100176698434, "ItemNumber": "AS2", "ItemDescription": "Camisa", "ItemStatusValue": "Inactive"}]}`)
			case "inventoryOnhandBalances":
				io.WriteString(w, `{"items": [
					{"InventoryItemId": 300100176698433, "ItemNumber": "AS1", "PrimaryUOMCode": "Ea", "SummaryLevel": "Subinventory", "PrimaryQuantity": 20},
					{"InventoryItemId": 300100176698433, "ItemNumber": "AS1", "PrimaryUOMCode": "Ea", "SummaryLevel": "Subinventory", "PrimaryQuantity": 5},
					{"InventoryItemId": 300100176698433, "ItemNumber": "AS1", "PrimaryUOMCode": "Ea", "SummaryLevel": "Organization", "PrimaryQuantity": 25}]}`)
			case "salesOrdersForOrderHub":
				if !strings.HasSuffix(q, "HeaderId>0") {
					io.WriteString(w, `{"items": []}`)
					return
				}
				io.WriteString(w, `{"items": [
					{"HeaderId": 11, "OrderNumber": "404087", "OnHoldFlag": false, "lines": {"hasMore": false, "items": [
						{"ProductNumber": "AS1", "OrderedQuantity": 2, "OrderedUOMCode": "Ea", "StatusCode": "AWAIT_SHIP", "RequestedFulfillmentOrganizationCode": "M1"},
						{"ProductNumber": "AS1", "OrderedQuantity": 9, "OrderedUOMCode": "Ea", "StatusCode": "SHIPPED", "RequestedFulfillmentOrganizationCode": "M1"},
						{"ProductNumber": "AS1", "OrderedQuantity": 9, "OrderedUOMCode": "Ea", "StatusCode": "AWAIT_SHIP", "RequestedFulfillmentOrganizationCode": "V1"}]}},
					{"HeaderId": 12, "OrderNumber": "404088", "OnHoldFlag": true, "lines": [
						{"ProductNumber": "AS1", "OrderedQuantity": 2, "OrderedUOMCode": "Ea", "StatusCode": "AWAIT_SHIP", "RequestedFulfillmentOrganizationCode": "M1"}]},
					{"HeaderId": 13, "OrderNumber": "404089", "OnHoldFlag": false, "lines": {"hasMore": true, "items": []}}]}`)
			case "salesOrdersForOrderHub/13/child/lines":
				io.WriteString(w, `{"items": [{"ProductNumber": "AS1", "OrderedQuantity": 1, "OrderedUOMCode": "Bx", "StatusCode": "AWAIT_SHIP", "RequestedFulfillmentOrganizationCode": "M1"}]}`)
			default:
				t.Errorf("unexpected %s", r.URL.Path)
			}
		})
	want(t, read(t, s, client), `[[
		{"erpId":"300100176698433","sku":"AS1","name":"Calça","barcode":null,"photoUrl":null,"active":true},
		{"erpId":"300100176698434","sku":"AS2","name":"Camisa","barcode":null,"photoUrl":null,"active":false}],
		[{"erpId":"300100176698433","units":25}],
		[{"erpId":"11","number":"404087","cancelled":false,"lines":[{"sku":"AS1","units":2}]}]]`)
}

func TestTriesAgainWhenTheERPFails(t *testing.T) {
	for _, c := range []struct {
		name               string
		failures, requests int
		check, works       bool
	}{
		{"one failure", 1, 3, false, true}, // the third one asks for the next page
		{"it stays down", 9, 3, false, false},
		{"a person waits", 1, 1, true, false},
	} {
		requests := 0
		s, client := start(t, Settings{Provider: OracleFusion, Site: "M1", Credentials: Credentials{Username: "u", Password: "p"}},
			func(w http.ResponseWriter, r *http.Request) {
				switch requests++; {
				case requests <= c.failures:
					w.WriteHeader(500)
				case strings.Contains(r.FormValue("q"), "ItemId>5"):
					io.WriteString(w, `{"items": []}`)
				default:
					io.WriteString(w, `{"items": [{"ItemId": 5, "ItemNumber": "A"}]}`)
				}
			})
		source, err := New(s, client)
		if err != nil {
			t.Fatal(err)
		}
		if c.check {
			source.(interface{ onlyFirstPage() }).onlyFirstPage()
		}
		if _, err = source.Products(t.Context()); (err == nil) != c.works || requests != c.requests {
			t.Errorf("%s: %v after %d requests", c.name, err, requests)
		}
	}
}

func TestFailuresOfAnERP(t *testing.T) {
	for name, test := range map[string]struct {
		status int
		body   string
		err    error
	}{
		"password":   {401, "", ErrNeedsAdministrator},
		"permission": {403, "", ErrNeedsAdministrator},
		"redirect":   {302, "", ErrNeedsAdministrator},
		"wrong path": {404, "", ErrInvalidData},
		"too busy":   {429, "", ErrUnavailable},
		"down":       {503, "", ErrUnavailable},
		"web page":   {200, "<html>secret-body</html>", ErrInvalidData},
		"endless":    {200, `{"items": [{"ItemId": 5, "ItemNumber": "A"}]}`, ErrInvalidData},
		"too large":  {200, `"` + strings.Repeat("a", maxResponseBytes) + `"`, ErrInvalidData},
	} {
		t.Run(name, func(t *testing.T) {
			s, client := start(t, Settings{Provider: OracleFusion, Site: "M1", Credentials: Credentials{Username: "u", Password: "secret-password"}},
				func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Location", "/login")
					w.WriteHeader(test.status)
					io.WriteString(w, test.body)
				})
			source, err := New(s, client)
			if err != nil {
				t.Fatal(err)
			}
			_, err = source.Products(t.Context())
			if !errors.Is(err, test.err) || strings.Contains(err.Error(), "secret") {
				t.Errorf("error = %v", err)
			}
		})
	}
}

func TestCheckNeedsProductsAndStock(t *testing.T) {
	s, client := start(t, Settings{Provider: OracleFusion, Site: "nowhere"}, func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, `{"items": []}`) })
	if err := Check(t.Context(), s, client); !errors.Is(err, ErrNoData) {
		t.Errorf("error = %v", err)
	}
}

func TestOnlyPublicAddresses(t *testing.T) {
	for address, public := range map[string]bool{
		"200.147.3.157": true, "2606:4700::1111": true,
		"127.0.0.1": false, "10.0.0.5": false, "172.16.0.1": false, "192.168.0.1": false, "169.254.169.254": false, "100.64.0.1": false,
		"0.0.0.0": false, "::1": false, "fd12::1": false, "fe80::1": false, "::ffff:10.0.0.5": false, "64:ff9b::a00:5": false, "2002:a00:5::1": false,
	} {
		if isPublic(netip.MustParseAddr(address)) != public {
			t.Errorf("%s: public = %v", address, !public)
		}
	}
	server := httptest.NewTLSServer(http.NotFoundHandler())
	defer server.Close()
	r, err := http.NewRequestWithContext(context.Background(), "GET", server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res, err := NewClient().Do(r); err == nil || !strings.Contains(err.Error(), "not public") {
		t.Errorf("the client reached a private address: %v, %v", res, err)
	}
}
