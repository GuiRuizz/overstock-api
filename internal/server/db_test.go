package server

import (
	"fmt"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/GuiRuizz/overstock-api/internal/api"
)

func TestDeadlockIsRetried(t *testing.T) {
	users := []uuid.UUID{addUser(t, api.Staff).Id, addUser(t, api.Staff).Id}
	var bothLocked, done sync.WaitGroup
	bothLocked.Add(2)
	runs := make([]int, 2)
	for i := range 2 {
		done.Go(func() {
			err := inTx(t.Context(), testDB, func(tx pgx.Tx) error {
				runs[i]++
				if _, err := tx.Exec(t.Context(), "SELECT FROM users WHERE id = $1 FOR UPDATE", users[i]); err != nil {
					return err
				}
				if runs[i] == 1 {
					bothLocked.Done()
					bothLocked.Wait()
				}
				_, err := tx.Exec(t.Context(), "UPDATE users SET version = version + 1 WHERE id = $1", users[1-i])
				return err
			})
			if err != nil {
				t.Error(err)
			}
		})
	}
	done.Wait()
	if runs[0]+runs[1] != 3 {
		t.Errorf("ran %v times, want one of them twice", runs)
	}
	if n := count(t, "SELECT sum(version) FROM users WHERE id = ANY($1)", users); n != 4 {
		t.Errorf("versions add up to %d, want each change once", n)
	}
}

func TestColumnsSwappingCodes(t *testing.T) {
	resetWarehouse(t)
	admin := adminToken(t)
	a, b := newColumn(t, admin, "A01", 1), newColumn(t, admin, "B01", 1)
	for range 3 {
		tx, err := testDB.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(t.Context())
		if _, err := tx.Exec(t.Context(), "SELECT FROM columns ORDER BY id FOR UPDATE"); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		var first, second *httptest.ResponseRecorder
		wg.Go(func() { first = patchColumn(admin, a.Id, 1, fmt.Sprintf(`"code":%q`, b.Code)) })
		wg.Go(func() { second = patchColumn(admin, b.Id, 1, fmt.Sprintf(`"code":%q`, a.Code)) })
		waitForBlocked(t, 2)
		if err := tx.Commit(t.Context()); err != nil {
			t.Fatal(err)
		}
		wg.Wait()
		wantProblem(t, first, 409, "column_code_taken")
		wantProblem(t, second, 409, "column_code_taken")
	}
}
