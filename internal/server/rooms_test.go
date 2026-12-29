package server

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/GuiRuizz/overstock-api/internal/api"
)

func roomBody(name string) string {
	return fmt.Sprintf(`{"name":%q,"floor":{"widthMm":6000,"depthMm":4000}}`, name)
}

func newRoom(t *testing.T, token, name string) api.Room {
	t.Helper()
	return decode[api.Room](t, post(token, "/rooms", uuid.NewString(), roomBody(name)), 201)
}

func readLayout(t *testing.T, token string) api.Layout {
	t.Helper()
	return decode[api.Layout](t, call("GET", "/layout", token, ""), 200)
}

func patchRoom(token string, room api.Room, change string) *httptest.ResponseRecorder {
	return call("PATCH", "/rooms/"+room.Id.String(), token, fmt.Sprintf(`{"version":%d,%s}`, room.Version, change))
}

func removeRoom(token string, room api.Room) *httptest.ResponseRecorder {
	return call("DELETE", fmt.Sprintf("/rooms/%s?version=%d", room.Id, room.Version), token, "")
}

func TestRooms(t *testing.T) {
	resetWarehouse(t)
	admin := adminToken(t)
	main := readLayout(t, admin).Rooms[0]
	if main.Name != "Sala principal" || main.Floor != nil {
		t.Errorf("first room = %+v", main)
	}
	wantProblem(t, removeRoom(admin, main), 409, "last_room")

	key := uuid.NewString()
	var cold api.Room
	for range 2 {
		cold = decode[api.Room](t, post(admin, "/rooms", key, roomBody(" Câmara fria ")), 201)
	}
	if cold.Name != "Câmara fria" || *cold.Floor != (api.FloorSize{WidthMm: 6000, DepthMm: 4000}) {
		t.Errorf("room = %+v", cold)
	}
	if rooms := readLayout(t, admin).Rooms; len(rooms) != 2 || rooms[1].Id != cold.Id {
		t.Errorf("rooms = %+v", rooms)
	}
	wantProblem(t, post(admin, "/rooms", uuid.NewString(), roomBody("CÂMARA FRIA")), 409, "room_name_taken")
	wantProblem(t, post(admin, "/rooms", uuid.NewString(), roomBody("  ")), 400, "validation_failed")
	wantProblem(t, patchRoom(admin, main, `"name":"câmara fria"`), 409, "room_name_taken")

	// Only the name changes, so the size stays.
	renamed := decode[api.Room](t, patchRoom(admin, cold, `"name":"Frios"`), 200)
	if renamed.Name != "Frios" || *renamed.Floor != *cold.Floor {
		t.Errorf("renamed = %+v", renamed)
	}
	wantProblem(t, patchRoom(admin, cold, `"name":"Outra"`), 409, "version_conflict")
	resized := decode[api.Room](t, patchRoom(admin, renamed, `"floor":{"widthMm":7000,"depthMm":4000}`), 200)
	if resized.Name != "Frios" || resized.Floor.WidthMm != 7000 {
		t.Errorf("resized = %+v", resized)
	}
	if w := removeRoom(admin, resized); w.Code != 204 {
		t.Fatalf("remove: %d %s", w.Code, w.Body)
	}
	wantProblem(t, removeRoom(admin, resized), 404, "not_found")
	newRoom(t, admin, "Frios") // the name is free again
}

func TestColumnsInRooms(t *testing.T) {
	resetWarehouse(t)
	admin := adminToken(t)
	first := readLayout(t, admin).Rooms[0]
	second := newRoom(t, admin, "Mezanino")
	in := func(code string, room uuid.UUID) string {
		return strings.Replace(columnBody(code, 1), "{", fmt.Sprintf(`{"roomId":%q,`, room), 1)
	}
	if c := newColumn(t, admin, "A01", 1); c.RoomId != first.Id {
		t.Errorf("without a room, the column went to %s", c.RoomId)
	}
	column := decode[api.Column](t, createColumn(admin, uuid.NewString(), in("B01", second.Id)), 201)
	if column.RoomId != second.Id {
		t.Errorf("room = %s, want %s", column.RoomId, second.Id)
	}
	// Codes name a place in the whole warehouse, so they do not repeat in another room.
	wantProblem(t, createColumn(admin, uuid.NewString(), in("A01", second.Id)), 409, "column_code_taken")
	wantProblem(t, createColumn(admin, uuid.NewString(), in("C01", uuid.New())), 409, "room_removed")
	wantProblem(t, removeRoom(admin, second), 409, "room_not_empty")

	moved := decode[api.Column](t, patchColumn(admin, column.Id, column.Version, fmt.Sprintf(`"roomId":%q`, first.Id)), 200)
	if moved.RoomId != first.Id || moved.Levels[0].Id != column.Levels[0].Id || moved.XMm != column.XMm {
		t.Errorf("moved = %+v", moved)
	}
	if w := removeRoom(admin, second); w.Code != 204 {
		t.Fatalf("remove: %d %s", w.Code, w.Body)
	}
	wantProblem(t, patchColumn(admin, moved.Id, moved.Version, fmt.Sprintf(`"roomId":%q`, second.Id)), 409, "room_removed")
}

// A column that arrives while its room is removed must not end in a room that is gone.
func TestRoomRemovedWhileAColumnArrives(t *testing.T) {
	resetWarehouse(t)
	admin := adminToken(t)
	room := newRoom(t, admin, "Mezanino")
	body := strings.Replace(columnBody("A01", 1), "{", fmt.Sprintf(`{"roomId":%q,`, room.Id), 1)
	answers := whileLocked(t, "SELECT FROM rooms WHERE id = $1 FOR UPDATE", room.Id,
		func() *httptest.ResponseRecorder { return removeRoom(admin, room) },
		func() *httptest.ResponseRecorder { return createColumn(admin, uuid.NewString(), body) })
	if answers[0].Code != 204 {
		t.Errorf("remove: %d %s", answers[0].Code, answers[0].Body)
	}
	wantProblem(t, answers[1], 409, "room_removed")
}

// The picker finishes one room before going to the next.
func TestWalkingOrderGoesRoomByRoom(t *testing.T) {
	c := newCountTest(t)
	room := newRoom(t, c.admin, "Mezanino")
	body := strings.NewReplacer("{", fmt.Sprintf(`{"roomId":%q,`, room.Id), `"yMm":200`, `"yMm":-900`).Replace(columnBody("Z01", 1))
	far := decode[api.Column](t, createColumn(c.admin, uuid.NewString(), body), 201).Levels[0].Id
	sku := addSku(t, "SKU000")
	place(t, c.admin, sku, far, "")
	d := order(t, c.staff, addOrder(t, "1001", "SKU000 1", "SKU001 1"))
	wantText(t, "tasks", tasks(d), "SKU001 1 A01-1, SKU000 1 Z01-1")

	id := openCount(t, c.admin, false).Id
	list := decode[api.CountLocations](t, call("GET", "/counts/"+id.String()+"/locations", c.staff, ""), 200).Items
	if last := list[len(list)-1].Location.Code; last != "Z01-1" {
		t.Errorf("last location to count = %s", last)
	}
}
