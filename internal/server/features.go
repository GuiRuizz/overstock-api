package server

import (
	"slices"

	"github.com/GuiRuizz/overstock-api/internal/api"
)

// featuresOn lists what the superadmin can turn off on each platform.
var featuresOn = map[api.LoginRequestClient][]api.Feature{
	api.Web: {api.FeatureOrders, api.FeatureCounts, api.FeatureMoves, api.FeatureHistory},
	api.App: {api.FeatureOrders, api.FeatureCounts, api.FeatureBarcode},
}

// featureOf is the feature that an operation belongs to. The others always work. A test compares it
// with `x-feature` in the contract.
var featureOf = map[string]api.Feature{
	"GET /orders":                                          api.FeatureOrders,
	"GET /orders/{orderId}":                                api.FeatureOrders,
	"POST /orders/{orderId}/picking/start":                 api.FeatureOrders,
	"POST /orders/{orderId}/picking/reallocate":            api.FeatureOrders,
	"POST /orders/{orderId}/picking/release":               api.FeatureOrders,
	"POST /orders/{orderId}/picking/complete":              api.FeatureOrders,
	"POST /orders/{orderId}/picks":                         api.FeatureOrders,
	"POST /orders/{orderId}/picks/{pickId}/undo":           api.FeatureOrders,
	"POST /orders/{orderId}/not-found-reports":             api.FeatureOrders,
	"POST /orders/{orderId}/returns":                       api.FeatureOrders,
	"GET /counts":                                          api.FeatureCounts,
	"POST /counts":                                         api.FeatureCounts,
	"GET /counts/{countId}":                                api.FeatureCounts,
	"GET /counts/{countId}/locations":                      api.FeatureCounts,
	"POST /counts/{countId}/locations/{locationId}/finish": api.FeatureCounts,
	"GET /counts/{countId}/not-found-skus":                 api.FeatureCounts,
	"POST /counts/{countId}/complete":                      api.FeatureCounts,
	"POST /counts/{countId}/cancel":                        api.FeatureCounts,
	"GET /counts/{countId}/result":                         api.FeatureCounts,
	"POST /placements/{placementId}/moves":                 api.FeatureMoves,
	"GET /stock-movements":                                 api.FeatureHistory,
}

func featureKey(client api.LoginRequestClient, f api.Feature) string {
	return string(client) + ":" + string(f)
}

// enabledFeatures returns what a company can use on a platform.
func enabledFeatures(client api.LoginRequestClient, disabled []string) []api.Feature {
	enabled := []api.Feature{}
	for _, f := range featuresOn[client] {
		if !slices.Contains(disabled, featureKey(client, f)) {
			enabled = append(enabled, f)
		}
	}
	return enabled
}

func companyFeatures(disabled []string) api.CompanyFeatures {
	return api.CompanyFeatures{Web: enabledFeatures(api.Web, disabled), App: enabledFeatures(api.App, disabled)}
}

// disabledFeatures is the opposite of companyFeatures. It refuses a feature that its platform does not have.
func disabledFeatures(enabled api.CompanyFeatures) ([]string, error) {
	disabled := []string{}
	for client, chosen := range map[api.LoginRequestClient][]api.Feature{api.Web: enabled.Web, api.App: enabled.App} {
		for _, f := range chosen {
			if !slices.Contains(featuresOn[client], f) {
				return nil, invalid(api.FieldError{Field: "features." + string(client), Code: "not_on_platform"})
			}
		}
		for _, f := range featuresOn[client] {
			if !slices.Contains(chosen, f) {
				disabled = append(disabled, featureKey(client, f))
			}
		}
	}
	return disabled, nil
}
