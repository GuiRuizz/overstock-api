package server

import (
	"encoding/json/v2"
	"errors"
	"net/http"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"

	"github.com/GuiRuizz/overstock-api/docs"
	"github.com/GuiRuizz/overstock-api/internal/api"
)

const (
	maxBodyBytes = 1 << 20
	// Anyone can send a sign-in, so its body is held to what the longest valid one needs.
	maxLoginBytes = 4 << 10
	// The longest photo that the contract accepts, in Base64, and the text of a message.
	maxPhotoBytes = 4<<20 + 64<<10
)

func loadContract() (*openapi3.T, error) {
	return openapi3.NewLoader().LoadFromData(docs.OpenAPI)
}

// validate checks the request against the contract before the handler sees it.
func validate(contract *openapi3.T, method, path string, next http.HandlerFunc) http.HandlerFunc {
	item := contract.Paths.Value(path)
	route := &routers.Route{Spec: contract, Path: path, PathItem: item, Method: method, Operation: item.GetOperation(method)}
	options := &openapi3filter.Options{
		AuthenticationFunc:  openapi3filter.NoopAuthenticationFunc, // authorize does this
		MultiError:          true,
		SkipSettingDefaults: true,
	}
	maxBytes := int64(maxBodyBytes)
	switch path {
	case "/auth/login":
		maxBytes = maxLoginBytes
	case "/company/photo", "/support-messages", "/companies/{companyId}/support-messages":
		maxBytes = maxPhotoBytes
	}
	return func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
		pathParams := map[string]string{}
		for _, p := range route.Operation.Parameters {
			if p.Value.In == openapi3.ParameterInPath {
				pathParams[p.Value.Name] = r.PathValue(p.Value.Name)
			}
		}
		err := openapi3filter.ValidateRequest(r.Context(), &openapi3filter.RequestValidationInput{
			Request: r, PathParams: pathParams, Route: route, Options: options,
		})
		if tooLarge := (*http.MaxBytesError)(nil); errors.As(err, &tooLarge) {
			writeProblem(w, r, api.Problem{Status: http.StatusRequestEntityTooLarge, Code: "request_too_large"})
			return
		}
		if err != nil {
			writeError(w, r, invalid(fieldErrors(err, "")...))
			return
		}
		next(w, r)
	}
}

// fieldErrors names the invalid fields and the rules they break. It never includes a value,
// because that could be a password.
func fieldErrors(err error, parameter string) []api.FieldError {
	switch e := err.(type) {
	case openapi3.MultiError:
		var all []api.FieldError
		for _, one := range e {
			all = append(all, fieldErrors(one, parameter)...)
		}
		return all
	case *openapi3filter.RequestError:
		if e.Parameter != nil {
			parameter = e.Parameter.Name
		}
		if e.Err != nil {
			return fieldErrors(e.Err, parameter)
		}
	case *openapi3.SchemaError:
		if parameter == "" {
			parameter = strings.Join(e.JSONPointer(), ".")
		}
		return []api.FieldError{{Field: parameter, Code: e.SchemaField}}
	}
	return []api.FieldError{{Field: parameter, Code: "invalid"}}
}

func validateUser(contract *openapi3.T, user api.UserCreate) []api.FieldError {
	err := contract.Components.Schemas["UserCreate"].Value.VisitJSON(map[string]any{
		"username": user.Username, "displayName": user.DisplayName, "role": string(user.Role), "password": user.Password,
	}, openapi3.EnableJSONSchema2020(), openapi3.MultiErrors())
	if err != nil {
		return fieldErrors(err, "")
	}
	return nil
}

// badParameter answers for parameters that the generated code cannot parse.
func badParameter(w http.ResponseWriter, r *http.Request, err error) {
	field := api.FieldError{Code: "invalid"}
	if e := (*api.InvalidParamFormatError)(nil); errors.As(err, &e) {
		field.Field = e.ParamName
	}
	writeError(w, r, invalid(field))
}

// readJSON uses json/v2 because it matches names exactly and refuses duplicates. The older package
// would accept `PASSWORD` for `password`, a field that validate has not checked.
func readJSON(r *http.Request, into any) error {
	if err := json.UnmarshalRead(r.Body, into); err != nil {
		return invalid()
	}
	return nil
}
