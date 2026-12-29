package erp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
)

// Fake reads its data from a JSON file each time, so editing the file simulates changes in the ERP,
// and `"unavailable": true` in it simulates an outage. It says nothing about how Lexos really works.
type Fake struct{ Path string }

type fakeData struct {
	Unavailable bool      `json:"unavailable"`
	Products    []Product `json:"products"`
	Stock       []Stock   `json:"stock"`
	Orders      []Order   `json:"orders"`
}

func (f *Fake) read() (data fakeData, err error) {
	content, err := os.ReadFile(f.Path)
	if err != nil {
		return data, fmt.Errorf("%w: %w", ErrInvalidData, err)
	}
	if err := json.Unmarshal(content, &data); err != nil {
		return data, fmt.Errorf("%w: %w", ErrInvalidData, err)
	}
	if data.Unavailable {
		return data, ErrUnavailable
	}
	return data, nil
}

func (f *Fake) Products(context.Context) ([]Product, error) {
	data, err := f.read()
	return data.Products, err
}

func (f *Fake) Stock(context.Context) ([]Stock, error) {
	data, err := f.read()
	return data.Stock, err
}

func (f *Fake) Orders(context.Context) ([]Order, error) {
	data, err := f.read()
	return data.Orders, err
}
