package erp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
)

// The ERPs that a company can connect. Lexos Hub will follow, once its API can be read: its
// documentation is only open to registered developers.
const (
	SAPBusinessOne = "sap_business_one"
	SAPS4HANA      = "sap_s4hana"
	Protheus       = "protheus"
	OracleFusion   = "oracle_fusion"
)

// ErrNoData means that the connection works, but shows no products or no stock.
var ErrNoData = errors.New("the ERP has no products or stock to show")

// Settings is how to reach the ERP of one company.
type Settings struct {
	Provider string
	// BaseURL has no slash at the end.
	BaseURL string
	// Company is the database in SAP Business One, and the tenant (company and branch) in Protheus.
	Company string
	// Site is the part of the ERP's stock that is in this warehouse: a warehouse in SAP Business One and
	// Protheus, a plant in S/4HANA and an inventory organization in Oracle.
	Site string
	Credentials
}

type Credentials struct {
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
	APIKey   string `json:"apiKey,omitempty"`
}

// Missing names the settings that the ERP needs and are empty, as in the contract.
func (s Settings) Missing() (fields []string) {
	needs := map[string]string{"username": s.Username, "password": s.Password}
	switch s.Provider {
	case SAPBusinessOne:
		needs["company"] = s.Company
	case SAPS4HANA:
		needs["site"] = s.Site
		if s.APIKey != "" {
			delete(needs, "username")
			delete(needs, "password")
		}
	case Protheus:
		needs["company"], needs["site"] = s.Company, s.Site
	case OracleFusion:
		needs["site"] = s.Site
	}
	for _, field := range []string{"company", "site", "username", "password"} {
		if value, needed := needs[field]; needed && value == "" {
			fields = append(fields, field)
		}
	}
	return fields
}

// New returns the adapter for one sync. It keeps what it has read, so do not use it twice. Close it if
// it is an io.Closer.
func New(s Settings, client *http.Client) (Source, error) {
	c := conn{client: client, Settings: s}
	switch s.Provider {
	case SAPBusinessOne:
		return &businessOne{conn: c}, nil
	case SAPS4HANA:
		return &s4hana{conn: c}, nil
	case Protheus:
		return &protheus{conn: c}, nil
	case OracleFusion:
		return &oracle{conn: c}, nil
	}
	return nil, fmt.Errorf("%w: unknown ERP %q", ErrNeedsAdministrator, s.Provider)
}

// Check reads the first page of the products, stock and orders, to find out whether the settings work.
func Check(ctx context.Context, s Settings, client *http.Client) error {
	source, err := New(s, client)
	if err != nil {
		return err
	}
	source.(interface{ onlyFirstPage() }).onlyFirstPage()
	if c, ok := source.(io.Closer); ok {
		defer c.Close()
	}
	products, err := source.Products(ctx)
	if err != nil {
		return err
	}
	stock, err := source.Stock(ctx)
	if err != nil {
		return err
	}
	if len(products) == 0 || len(stock) == 0 {
		return ErrNoData
	}
	_, err = source.Orders(ctx)
	return err
}

// NewClient returns the client for ERPs. An administrator types the address, so it only connects to
// public ones: nobody can use it to reach the servers next to the API.
func NewClient() *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
		// The name is already resolved here, so a name that points to a private address is refused too.
		if to, err := netip.ParseAddrPort(address); err != nil || !isPublic(to.Addr()) {
			return errors.New("the address is not public")
		}
		return nil
	}}
	return &http.Client{
		Transport: &http.Transport{
			DialContext:           dialer.DialContext,
			ForceAttemptHTTP2:     true,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: time.Minute,
			IdleConnTimeout:       time.Minute,
		},
		// Another address must not receive the credentials.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// Special ranges that netip has no method for. Some of them lead to IPv4 addresses inside IPv6 ones.
var notPublic = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"), netip.MustParsePrefix("240.0.0.0/4"), netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"), netip.MustParsePrefix("2001::/32"), netip.MustParsePrefix("2002::/16"),
}

func isPublic(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return false
	}
	for _, p := range notPublic {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

const (
	maxResponseBytes = 16 << 20
	// shortcut: more rows than this fail the sync, save in batches when a company has that many.
	maxRows = 200_000
)

// conn has what the adapters share.
type conn struct {
	Settings
	client    *http.Client
	firstPage bool
}

func (c *conn) onlyFirstPage() { c.firstPage = true }

// retryAfter is how long to wait before each new try. One failed page would waste a long sync.
var retryAfter = []time.Duration{2 * time.Second, 10 * time.Second}

// do sends a request and reads the JSON answer. Its errors hold no address, query or body. Reading is
// tried again when the ERP fails, except during a check, because a person waits for that one.
func (c *conn) do(ctx context.Context, method, path string, query url.Values, header http.Header, body io.Reader, into any) (*http.Response, error) {
	res, err := c.try(ctx, method, path, query, header, body, into)
	if method != "GET" || c.firstPage {
		return res, err
	}
	for _, wait := range retryAfter {
		if !errors.Is(err, ErrUnavailable) {
			break
		}
		select {
		case <-ctx.Done():
			return res, err
		case <-time.After(wait):
		}
		res, err = c.try(ctx, method, path, query, header, body, into)
	}
	return res, err
}

func (c *conn) try(ctx context.Context, method, path string, query url.Values, header http.Header, body io.Reader, into any) (*http.Response, error) {
	address := c.BaseURL + path
	if len(query) > 0 {
		// Some ERPs do not read a plus sign as a space.
		address += "?" + strings.ReplaceAll(query.Encode(), "+", "%20")
	}
	r, err := http.NewRequestWithContext(ctx, method, address, body)
	if err != nil {
		return nil, fmt.Errorf("%w: the address is not valid", ErrNeedsAdministrator)
	}
	if header != nil {
		r.Header = header
	}
	r.Header.Set("Accept", "application/json")
	res, err := c.client.Do(r)
	if err != nil {
		if e := (*url.Error)(nil); errors.As(err, &e) {
			err = e.Err
		}
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	defer res.Body.Close()
	switch status := res.StatusCode; {
	case status == 401, status == 403, status >= 300 && status < 400: // some answer with a redirect to a sign-in page
		return nil, fmt.Errorf("%w: %s answered %d", ErrNeedsAdministrator, path, status)
	case status == 408, status == 429, status >= 500:
		return nil, fmt.Errorf("%w: %s answered %d", ErrUnavailable, path, status)
	case status >= 400:
		return nil, fmt.Errorf("%w: %s answered %d", ErrInvalidData, path, status)
	}
	if into == nil {
		return res, nil
	}
	content, err := io.ReadAll(io.LimitReader(res.Body, maxResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	if len(content) > maxResponseBytes {
		return nil, fmt.Errorf("%w: %s sent too much in one page", ErrInvalidData, path)
	}
	if json.Unmarshal(content, into) != nil { // the error could quote the content
		return nil, fmt.Errorf("%w: %s did not send the expected JSON", ErrInvalidData, path)
	}
	return res, nil
}

// readAll reads every page. next returns the rows after a key, in the order of that key. Unlike a page
// number, this neither skips nor repeats a row when the ERP changes meanwhile.
func readAll[T any, K comparable](c *conn, next func(after K) ([]T, error), key func(T) K) (all []T, err error) {
	var after K
	for {
		page, err := next(after)
		if err != nil {
			return nil, err
		}
		if len(page) == 0 {
			return all, nil
		}
		all = append(all, page...)
		last := key(page[len(page)-1])
		if last == after || len(all) > maxRows {
			return nil, fmt.Errorf("%w: the pages do not end", ErrInvalidData)
		}
		if after = last; c.firstPage {
			return all, nil
		}
	}
}

// readAllByNumber is for rows without a single key. A change during the reading can put a figure wrong
// until the next sync.
func readAllByNumber[T any](c *conn, size int, page func(skip int) ([]T, error)) (all []T, err error) {
	for {
		rows, err := page(len(all))
		if err != nil {
			return nil, err
		}
		all = append(all, rows...)
		if len(rows) < size || c.firstPage {
			return all, nil
		}
		if len(all) > maxRows {
			return nil, fmt.Errorf("%w: the pages do not end", ErrInvalidData)
		}
	}
}

// quote writes a text for the filters of OData and SQL.
func quote(text string) string { return "'" + strings.ReplaceAll(text, "'", "''") + "'" }

// stockUnits drops the part of a unit, and a figure below zero, which some ERPs allow.
func stockUnits(quantity float64) int {
	return int(math.Max(0, math.Min(math.Floor(quantity+1e-6), 1e12)))
}

// orderUnits is false for a quantity that nobody can pick in whole units.
func orderUnits(quantity float64) (int, bool) {
	units := math.Round(quantity)
	return int(units), units >= 1 && units <= 1e12 && math.Abs(quantity-units) < 1e-6
}

func productName(name, sku string) string {
	if name = strings.TrimSpace(name); name == "" {
		return sku
	}
	return name
}

func optional(text string) *string {
	if text = strings.TrimSpace(text); text == "" {
		return nil
	}
	return &text
}

// orderList puts lines together into orders, in the order they came. An order with a line that cannot
// be picked as it is stays out as a whole, so nobody ships a part of it by mistake.
type orderList struct {
	orders []*Order
	byID   map[string]*Order
	unfit  map[string]bool
}

func (l *orderList) add(id, number, sku string, quantity float64, sameUnit bool) {
	if l.byID == nil {
		l.byID, l.unfit = map[string]*Order{}, map[string]bool{}
	}
	units, whole := orderUnits(quantity)
	if !whole || !sameUnit || sku == "" {
		l.unfit[id] = true
		return
	}
	o := l.byID[id]
	if o == nil {
		o = &Order{ErpID: id, Number: number}
		l.byID[id] = o
		l.orders = append(l.orders, o)
	}
	o.Lines = append(o.Lines, OrderLine{SKU: sku, Units: units})
}

func (l *orderList) finish(ctx context.Context, provider string) []Order {
	list := []Order{}
	for _, o := range l.orders {
		if !l.unfit[o.ErpID] {
			list = append(list, *o)
		}
	}
	if len(l.unfit) > 0 {
		slog.WarnContext(ctx, "orders left out: a line is not in whole units of the product", "provider", provider, "orders", len(l.unfit))
	}
	return list
}
