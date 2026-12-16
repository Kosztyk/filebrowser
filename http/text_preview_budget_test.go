package fbhttp

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPreviewWindowBudgets(t *testing.T) {
	_, d, scope, _ := featureFixture(t)
	get := func(path string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest("GET", path, nil)
		r.Header.Set("X-Auth", signToken(t, d.user.Perm, d.settings.Key))
		w := httptest.NewRecorder()
		handle(textPreviewHandler, "", d.store, d.server, d.features).ServeHTTP(w, r)
		return w
	}
	fixtureFile(t, scope, "wide.csv", strings.Repeat(",", 256)+"end\n")
	if w := get("/wide.csv?csv=true"); w.Code != 413 {
		t.Fatalf("too many columns returned %d", w.Code)
	}
	row := strings.Repeat("x,", 199) + "x\n"
	fixtureFile(t, scope, "table.csv", strings.Repeat(row, 101))
	offset := 0
	for _, want := range []int{100, 1} {
		w := get(fmt.Sprintf("/table.csv?csv=true&offset=%d", offset))
		var chunk struct {
			Rows [][]string
			Next int
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &chunk) != nil || len(chunk.Rows) != want || chunk.Next != offset+want*len(row) {
			t.Fatalf("status %d, rows %d, next %d", w.Code, len(chunk.Rows), chunk.Next)
		}
		offset = chunk.Next
	}
	fixtureFile(t, scope, "text.log", "abc🙂def")
	w := get("/text.log?bytes=5")
	var result struct {
		Text string
		Next int
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Text != "abc" || result.Next != 3 {
		t.Fatal(w.Code, w.Body.String())
	}
	fixtureFile(t, scope, "bad.log", "abc\xffdef")
	if w := get("/bad.log?bytes=6"); w.Code != 415 {
		t.Fatalf("invalid text returned %d", w.Code)
	}
}
