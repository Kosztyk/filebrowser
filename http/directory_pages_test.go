package fbhttp

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/filebrowser/filebrowser/v2/files"
	"github.com/maruel/natural"
)

// Pages must be one consistent folders-first sequence in either direction,
// including the page that straddles the folder/file boundary.
func TestDirectoryPagesKeepSectionsInEverySort(t *testing.T) {
	f, d, scope, _ := featureFixture(t)
	for i := 0; i < 251; i++ {
		name := filepath.Join(scope, fmt.Sprintf("dir-%d", i))
		if err := os.Mkdir(name, 0700); err != nil {
			t.Fatal(err)
		}
		stamp := time.Unix(1700000000+int64(i), 0)
		if err := os.Chtimes(name, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 257; i++ {
		name := fmt.Sprintf("file-%d.txt", i)
		fixtureFile(t, scope, name, strings.Repeat("x", i+1))
		stamp := time.Unix(1700000000+int64(i), 0)
		if err := os.Chtimes(filepath.Join(scope, name), stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	for _, by := range []string{"name", "size", "modified"} {
		for _, asc := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/%t", by, asc), func(t *testing.T) {
				query := fmt.Sprintf("/?paged=true&sort=%s&asc=%t&limit=73", by, asc)
				w := httptest.NewRecorder()
				status, err := f.directoryPage(w, httptest.NewRequest("GET", query, nil), d)
				if err != nil || status != 0 || w.Code != 202 {
					t.Fatal(status, w.Code, err)
				}
				var pending struct {
					JobID string `json:"jobId"`
				}
				if err = json.Unmarshal(w.Body.Bytes(), &pending); err != nil {
					t.Fatal(err)
				}
				j, err := f.get(pending.JobID)
				if err != nil {
					t.Fatal(err)
				}
				if done := runJob(t, f, j); done.State != "succeeded" {
					t.Fatal(done.Message)
				}
				var all []files.FileInfo
				for offset := 0; offset < 508; offset += 73 {
					w = httptest.NewRecorder()
					status, err = f.directoryPage(w, httptest.NewRequest("GET", query+fmt.Sprintf("&snapshot=%s&offset=%d", j.ID, offset), nil), d)
					if err != nil || status != 0 {
						t.Fatal(status, err)
					}
					var page struct {
						Items []files.FileInfo
						Page  struct{ Total, NumDirs, NumFiles int }
					}
					if err = json.Unmarshal(w.Body.Bytes(), &page); err != nil {
						t.Fatal(err)
					}
					if page.Page.Total != 508 || page.Page.NumDirs != 251 || page.Page.NumFiles != 257 {
						t.Fatal(page.Page)
					}
					all = append(all, page.Items...)
				}
				if len(all) != 508 {
					t.Fatal(len(all))
				}
				seen := map[string]bool{}
				for i, item := range all {
					if seen[item.Name] {
						t.Fatal("duplicate", item.Name)
					}
					seen[item.Name] = true
					if item.IsDir != (i < 251) {
						t.Fatalf("section order at %d: %s", i, item.Name)
					}
					if i == 0 || all[i-1].IsDir != item.IsDir {
						continue
					}
					prev := all[i-1]
					switch by {
					case "name":
						increasing := natural.Less(strings.ToLower(prev.Name), strings.ToLower(item.Name))
						if increasing == asc {
							t.Fatalf("name order: %s, %s", prev.Name, item.Name)
						}
					case "size":
						if (asc && prev.Size > item.Size) || (!asc && prev.Size < item.Size) {
							t.Fatalf("size order: %d, %d", prev.Size, item.Size)
						}
					case "modified":
						if (asc && prev.ModTime.After(item.ModTime)) || (!asc && prev.ModTime.Before(item.ModTime)) {
							t.Fatal("modified order", prev.Name, item.Name)
						}
					}
				}
			})
		}
	}
}

func TestDirectoryPageRecoversEvictedIndex(t *testing.T) {
	t.Run("browser", func(t *testing.T) { testEvictedIndex(t, "") })
	t.Run("repeated-key", func(t *testing.T) { testEvictedIndex(t, "repeat-listing") })
}

func testEvictedIndex(t *testing.T, key string) {
	f, d, scope, journal := featureFixture(t)
	d.idempotency = key
	for i := 0; i < 9; i++ {
		if err := os.Mkdir(filepath.Join(scope, fmt.Sprintf("d%d", i)), 0700); err != nil {
			t.Fatal(err)
		}
	}
	fixtureFile(t, scope, "d0/example.txt", "hello")
	visit := func(i int, snapshot string, want int) string {
		t.Helper()
		w := httptest.NewRecorder()
		url := fmt.Sprintf("/d%d/?paged=true&limit=200&offset=0", i)
		if snapshot != "" {
			url += "&snapshot=" + snapshot
		}
		status, err := f.directoryPage(w, httptest.NewRequest("GET", url, nil), d)
		if status == 0 {
			status = w.Code
		}
		if status != want {
			t.Fatalf("GET %s got %d, want %d (%v)", url, status, want, err)
		}
		if want == 409 {
			return ""
		}
		if err != nil {
			t.Fatal(err)
		}
		var response struct {
			JobID string `json:"jobId"`
			Items []files.FileInfo
			Page  struct{ Snapshot string }
		}
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		if want == 200 {
			if len(response.Items) != 1 || response.Items[0].Name != "example.txt" {
				t.Fatal("incorrect listing", response.Items)
			}
			return response.Page.Snapshot
		}
		j, err := f.get(response.JobID)
		if err != nil {
			t.Fatal(err)
		}
		if done := runJob(t, f, j); done.State != "succeeded" {
			t.Fatal(done.Message)
		}
		return j.ID
	}
	old := visit(0, "", 202)
	for i := 1; i < 8; i++ {
		visit(i, "", 202)
	}
	if visit(0, "", 200) != old {
		t.Fatal("lost an existing index")
	}
	visit(8, "", 202)
	f = restartFeatures(t, f, d, journal)
	visit(0, old, 409) // Never silently switch snapshots while paging.
	next := visit(0, "", 202)
	if next == old || visit(0, next, 200) != next || visit(0, "", 200) != next {
		t.Fatal("the replacement index was not reused")
	}
	visit(0, old, 409)
}
