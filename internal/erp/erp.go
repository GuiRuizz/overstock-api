// Package erp is the boundary to the ERP, written in Overstock's terms (FR-31).
package erp

import (
	"context"
	"errors"
)

// A Source hides everything specific to the ERP: paging, limits and tokens. An error it returns must
// wrap one of the three below, and must not hold credentials or customer data, because it is logged.
type Source interface {
	// Products returns every product.
	Products(ctx context.Context) ([]Product, error)
	// Stock returns the stock figure of every product that has one.
	Stock(ctx context.Context) ([]Stock, error)
}

var (
	ErrUnavailable        = errors.New("the ERP is unavailable")
	ErrNeedsAdministrator = errors.New("the ERP connection needs an administrator")
	ErrInvalidData        = errors.New("the ERP sent invalid data")
)

// Product has the ERP's own ID, which identifies it, and the SKU code that people see.
type Product struct {
	LexosID  string  `json:"lexosId"`
	SKU      string  `json:"sku"`
	Name     string  `json:"name"`
	Barcode  *string `json:"barcode"`
	PhotoURL *string `json:"photoUrl"`
	Active   bool    `json:"active"`
}

type Stock struct {
	LexosID string `json:"lexosId"`
	Units   int    `json:"units"`
}
