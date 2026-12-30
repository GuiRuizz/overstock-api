package server

import (
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/GuiRuizz/overstock-api/internal/api"
)

func TestServerEnforcesTheFeaturesOfTheContract(t *testing.T) {
	for path, item := range testContract(t).Paths.Map() {
		for method, op := range item.Operations() {
			want, _ := op.Extensions["x-feature"].(string)
			if got := featureOf[method+" "+path]; string(got) != want {
				t.Errorf("%s %s is checked as %q, and the contract says %q", method, path, got, want)
			}
		}
	}
}

func TestFeaturesByCompanyAndPlatform(t *testing.T) {
	super := superadminToken(t)
	company, name := newCompany(t, super, "Another")
	_, otherName := newCompany(t, super, "Second")
	app, other := signIn(t, name), signIn(t, otherName)
	cookie := login(name, testPassword, "web").Result().Cookies()[0].Value
	me := func(token string) []api.Feature {
		return decode[api.CurrentUser](t, call("GET", "/me", token, ""), 200).Features
	}
	want := func(when string, token string, features ...api.Feature) {
		t.Helper()
		if got := me(token); !slices.Equal(got, features) {
			t.Errorf("%s: features = %v, want %v", when, got, features)
		}
	}

	if len(company.Features.Web) != 4 || len(company.Features.App) != 3 {
		t.Errorf("a new company has %+v", company.Features)
	}
	want("app at first", app, api.FeatureOrders, api.FeatureCounts, api.FeatureBarcode)
	want("web at first", cookie, api.FeatureOrders, api.FeatureCounts, api.FeatureMoves, api.FeatureHistory)
	want("superadmin", super)

	// Counts only on the web, and orders only in the app.
	company = decode[api.Company](t, patchCompany(super, company, `"features":{"web":["counts","moves"],"app":["orders"]}`), 200)
	if !slices.Equal(company.Features.App, []api.Feature{api.FeatureOrders}) {
		t.Errorf("saved %+v", company.Features)
	}
	want("app", app, api.FeatureOrders)
	want("web", cookie, api.FeatureCounts, api.FeatureMoves)
	if signedIn := decode[api.LoginResponse](t, login(name, testPassword, "app"), 200); !slices.Equal(signedIn.User.Features, company.Features.App) {
		t.Errorf("sign-in gives %v", signedIn.User.Features)
	}
	decode[api.CountPage](t, call("GET", "/counts", cookie, ""), 200)
	wantProblem(t, call("GET", "/counts", app, ""), 403, "feature_disabled")
	wantProblem(t, post(app, "/counts", uuid.NewString(), `{"withQuantities":false}`), 403, "feature_disabled")
	decode[api.OrderPage](t, call("GET", "/orders", app, ""), 200)
	wantProblem(t, call("GET", "/orders", cookie, ""), 403, "feature_disabled")
	wantProblem(t, call("GET", "/stock-movements", cookie, ""), 403, "feature_disabled")
	decode[api.CountPage](t, call("GET", "/counts", other, ""), 200)

	// A change of something else keeps them.
	company = decode[api.Company](t, patchCompany(super, company, `"active":true`), 200)
	if len(company.Features.Web) != 2 || len(company.Features.App) != 1 {
		t.Errorf("another change left %+v", company.Features)
	}
	wantProblem(t, patchCompany(super, company, `"features":{"web":["barcode"],"app":[]}`), 400, "validation_failed")
	wantProblem(t, patchCompany(super, company, `"features":{"web":["unknown"],"app":[]}`), 400, "validation_failed")
}
