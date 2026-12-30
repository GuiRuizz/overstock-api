package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/GuiRuizz/overstock-api/internal/api"
)

// memoryPhotos stands in for the storage. Tests run one at a time.
type memoryPhotos struct {
	saved map[uuid.UUID][]byte
	down  bool
}

var testPhotos = &memoryPhotos{saved: map[uuid.UUID][]byte{}}

func (m *memoryPhotos) Put(_ context.Context, id uuid.UUID, photo []byte) error {
	if m.down {
		return errors.New("down")
	}
	m.saved[id] = photo
	return nil
}

func (m *memoryPhotos) Get(_ context.Context, id uuid.UUID) ([]byte, error) {
	if photo, ok := m.saved[id]; ok && !m.down {
		return photo, nil
	}
	return nil, errors.New("down or missing")
}

func (m *memoryPhotos) Remove(_ context.Context, id uuid.UUID) error {
	delete(m.saved, id)
	return nil
}

func jpegOf(t *testing.T, width int) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := jpeg.Encode(&b, image.NewGray(image.Rect(0, 0, width, 1)), nil); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func photoBody(photo []byte) string {
	return fmt.Sprintf(`{"photo":%q}`, base64.StdEncoding.EncodeToString(photo))
}

func getPhoto(token string, id uuid.UUID) *httptest.ResponseRecorder {
	return call("GET", "/photos/"+id.String(), token, "")
}

func wantPhoto(t *testing.T, w *httptest.ResponseRecorder, want []byte) {
	t.Helper()
	h := w.Header()
	if w.Code != 200 || !bytes.Equal(w.Body.Bytes(), want) || h.Get("Content-Type") != "image/jpeg" || h.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("photo = %d, %d bytes, %v", w.Code, w.Body.Len(), h)
	}
}

func TestCompanyPhoto(t *testing.T) {
	super := superadminToken(t)
	company, name := newCompany(t, super, "Another")
	admin := signIn(t, name)
	photoID := func(token string) *uuid.UUID {
		return decode[api.CurrentUser](t, call("GET", "/me", token, ""), 200).Warehouse.PhotoId
	}
	set := func(photo []byte) *httptest.ResponseRecorder {
		return call("PUT", "/company/photo", admin, photoBody(photo))
	}
	if photoID(admin) != nil {
		t.Fatal("a new company has a photo")
	}
	first, second := jpegOf(t, 1), jpegOf(t, 2)
	if w := set(first); w.Code != 204 {
		t.Fatalf("set = %d %s", w.Code, w.Body)
	}
	old := *photoID(admin)
	wantPhoto(t, getPhoto(admin, old), first)

	staff := newUsername()
	decode[api.User](t, post(admin, "/users", uuid.NewString(),
		fmt.Sprintf(`{"username":%q,"displayName":"x","role":"staff","password":%q}`, staff, testPassword)), 201)
	staffToken := signIn(t, staff)
	wantPhoto(t, getPhoto(staffToken, old), first)
	wantProblem(t, call("PUT", "/company/photo", staffToken, photoBody(first)), 403, "role_not_allowed")
	// Not another company, and not the superadmin, who sees nothing inside one.
	wantProblem(t, getPhoto(adminToken(t), old), 404, "not_found")
	wantProblem(t, getPhoto(super, old), 404, "not_found")

	if w := set(second); w.Code != 204 {
		t.Fatalf("replace = %d %s", w.Code, w.Body)
	}
	current := *photoID(admin)
	wantPhoto(t, getPhoto(admin, current), second)
	wantProblem(t, getPhoto(admin, old), 404, "not_found")
	if _, kept := testPhotos.saved[old]; kept {
		t.Error("the replaced photo is still stored")
	}

	var asPNG bytes.Buffer
	if err := png.Encode(&asPNG, image.NewGray(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][]byte{asPNG.Bytes(), []byte("<script>"), jpegOf(t, maxPhotoSide+1)} {
		wantProblem(t, set(bad), 400, "validation_failed")
	}
	wantProblem(t, call("PUT", "/company/photo", admin, `{"photo":"not base64!"}`), 400, "validation_failed")
	wantProblem(t, call("PUT", "/company/photo", admin, `{"photo":"`+strings.Repeat("A", maxPhotoBytes)+`"}`), 413, "request_too_large")

	testPhotos.down = true
	refused, unreadable := set(first), getPhoto(admin, current)
	testPhotos.down = false
	wantProblem(t, refused, 503, "photos_unavailable")
	wantProblem(t, unreadable, 503, "photos_unavailable")
	if *photoID(admin) != current {
		t.Error("the failure changed the photo")
	}

	if w := call("DELETE", "/company/photo", admin, ""); w.Code != 204 || photoID(admin) != nil {
		t.Errorf("remove = %d %s", w.Code, w.Body)
	}
	set(first)
	stored := *photoID(admin)
	if w := deleteCompany(super, company); w.Code != 204 {
		t.Fatalf("delete company = %d %s", w.Code, w.Body)
	}
	if _, kept := testPhotos.saved[stored]; kept {
		t.Error("the photo outlived its company")
	}
}

func TestPhotosInSupportMessages(t *testing.T) {
	super := superadminToken(t)
	company, name := newCompany(t, super, "Another")
	admin := signIn(t, name)
	path := "/companies/" + company.Id.String() + "/support-messages"
	withText := func(text string, photo []byte) string {
		return fmt.Sprintf(`{"body":%q,"photo":%q}`, text, base64.StdEncoding.EncodeToString(photo))
	}

	before := len(testPhotos.saved)
	key, photo := uuid.NewString(), jpegOf(t, 1)
	sent := decode[api.SupportMessage](t, post(admin, "/support-messages", key, withText("", photo)), 201)
	again := decode[api.SupportMessage](t, post(admin, "/support-messages", key, withText("", photo)), 201)
	if sent.PhotoId == nil || again.PhotoId == nil || *again.PhotoId != *sent.PhotoId || len(testPhotos.saved) != before+1 {
		t.Fatalf("sent = %+v, again = %+v", sent, again)
	}
	wantProblem(t, post(admin, "/support-messages", key, withText("", jpegOf(t, 2))), 422, "idempotency_key_reused")
	answer := decode[api.SupportMessage](t, post(super, path, uuid.NewString(), withText("Veja", jpegOf(t, 3))), 201)
	for _, token := range []string{admin, super} {
		wantPhoto(t, getPhoto(token, *sent.PhotoId), photo)
		wantPhoto(t, getPhoto(token, *answer.PhotoId), jpegOf(t, 3))
	}
	items := decode[api.SupportMessagePage](t, call("GET", path, super, ""), 200).Items
	if len(items) != 2 || items[0].PhotoId == nil || *items[0].PhotoId != *answer.PhotoId || items[0].Body != "Veja" {
		t.Errorf("messages = %+v", items)
	}

	staff := newUsername()
	decode[api.User](t, post(admin, "/users", uuid.NewString(),
		fmt.Sprintf(`{"username":%q,"displayName":"x","role":"staff","password":%q}`, staff, testPassword)), 201)
	wantProblem(t, getPhoto(signIn(t, staff), *sent.PhotoId), 404, "not_found")
	wantProblem(t, getPhoto(adminToken(t), *sent.PhotoId), 404, "not_found")
	wantProblem(t, post(admin, "/support-messages", uuid.NewString(), `{"body":""}`), 400, "validation_failed")

	testPhotos.down = true
	refused := post(admin, "/support-messages", uuid.NewString(), withText("x", photo))
	testPhotos.down = false
	wantProblem(t, refused, 503, "photos_unavailable")
	if n := len(decode[api.SupportMessagePage](t, call("GET", path, super, ""), 200).Items); n != 2 {
		t.Errorf("%d messages after the failure", n)
	}
}
