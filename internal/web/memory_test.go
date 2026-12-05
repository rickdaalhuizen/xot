package web_test

import (
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestMemoryListsNotesAndDeleteRemovesOne(t *testing.T) {
	a := start(t, unusedProviderURL)
	for _, n := range [][2]string{{"/memories/b.md", "likes tea"}, {"/memories/a.md", "lives in Ghent"}} {
		if _, err := a.db.Write.Exec(`INSERT INTO memory_notes (path, body, source, updated_at_unix_ms) VALUES (?, ?, 'owner', 1)`, n[0], n[1]); err != nil {
			t.Fatal(err)
		}
	}

	status, body := request(t, a.client, "GET", a.url+"/api/memory", "")
	if status != http.StatusOK {
		t.Fatalf("GET /api/memory = %d %s", status, body)
	}
	var list []struct {
		ID   int64
		Path string
		Body string
	}
	if err := json.Unmarshal([]byte(body), &list); err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].Path != "/memories/a.md" || list[0].Body != "lives in Ghent" {
		t.Fatalf("notes = %+v, want a.md first with its body", list)
	}

	if status, _ := request(t, a.client, "POST", a.url+"/api/memory/"+strconv.FormatInt(list[0].ID, 10)+"/delete", ""); status != http.StatusNoContent {
		t.Fatalf("delete = %d, want 204", status)
	}
	if status, _ := request(t, a.client, "POST", a.url+"/api/memory/"+strconv.FormatInt(list[0].ID, 10)+"/delete", ""); status != http.StatusNotFound {
		t.Errorf("deleting twice = %d, want 404", status)
	}
	if status, _ := request(t, a.client, "POST", a.url+"/api/memory/x/delete", ""); status != http.StatusBadRequest {
		t.Errorf("non-numeric id = %d, want 400", status)
	}
	_, body = request(t, a.client, "GET", a.url+"/api/memory", "")
	var rest []struct{ Path string }
	if err := json.Unmarshal([]byte(body), &rest); err != nil {
		t.Fatal(err)
	}
	if len(rest) != 1 || rest[0].Path != "/memories/b.md" {
		t.Errorf("notes after delete = %+v, want only b.md", rest)
	}
}

func TestMemorySearchKeepsNotesWithEveryWordAsPrefix(t *testing.T) {
	a := start(t, unusedProviderURL)
	for _, n := range [][2]string{
		{"/memories/people/ann.md", "Ann lives in Ghent and likes tea"},
		{"/memories/people/bob.md", "Bob lives in Antwerp"},
		{"/memories/routines/morning.md", "Tea at seven"},
	} {
		if _, err := a.db.Write.Exec(`INSERT INTO memory_notes (path, body, source, updated_at_unix_ms) VALUES (?, ?, 'owner', 1)`, n[0], n[1]); err != nil {
			t.Fatal(err)
		}
	}
	cases := []struct {
		query string
		want  []string
	}{
		{"tea", []string{"/memories/people/ann.md", "/memories/routines/morning.md"}},
		{"lives%20ghe", []string{"/memories/people/ann.md"}},
		{"routines", []string{"/memories/routines/morning.md"}},
		{"%22", nil},
		{"nothing", nil},
		{"%20", []string{"/memories/people/ann.md", "/memories/people/bob.md", "/memories/routines/morning.md"}},
	}
	for _, c := range cases {
		status, body := request(t, a.client, "GET", a.url+"/api/memory?q="+c.query, "")
		if status != http.StatusOK {
			t.Fatalf("q=%q = %d %s, want 200", c.query, status, body)
		}
		var list []struct{ Path string }
		if err := json.Unmarshal([]byte(body), &list); err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, n := range list {
			got = append(got, n.Path)
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("q=%q paths = %v, want %v", c.query, got, c.want)
		}
	}
}

func TestNoMemoryIsAnEmptyList(t *testing.T) {
	a := start(t, unusedProviderURL)
	if status, body := request(t, a.client, "GET", a.url+"/api/memory", ""); status != http.StatusOK || body != "[]\n" {
		t.Errorf("GET /api/memory = %d %q, want 200 []", status, body)
	}
}

func TestMemoryPostCreatesAndReplacesAnOwnerNoteFoundBySearch(t *testing.T) {
	a := start(t, unusedProviderURL)
	post := func(body string) int {
		status, _ := request(t, a.client, "POST", a.url+"/api/memory", body)
		return status
	}
	if status := post(`{"path":"/memories/people/ann.md","body":"likes tea"}`); status != http.StatusNoContent {
		t.Fatalf("create = %d, want 204", status)
	}
	if status := post(`{"path":"/memories/people/ann.md","body":"likes coffee"}`); status != http.StatusNoContent {
		t.Fatalf("replace = %d, want 204", status)
	}
	if _, err := a.db.Write.Exec(`UPDATE memory_notes SET source = 'run 3'`); err != nil {
		t.Fatal(err)
	}
	if status := post(`{"path":"/memories/people/ann.md","body":"likes cocoa"}`); status != http.StatusNoContent {
		t.Fatalf("second replace = %d, want 204", status)
	}

	var n int
	var body, source string
	if err := a.db.Read.QueryRow(`SELECT COUNT(*), body, source FROM memory_notes`).Scan(&n, &body, &source); err != nil {
		t.Fatal(err)
	}
	if n != 1 || body != "likes cocoa" || source != "owner" {
		t.Errorf("notes = %d, body %q, source %q, want one owner note with the last body", n, body, source)
	}
	for query, want := range map[string]int{"cocoa": 1, "tea": 0, "coffee": 0} {
		_, out := request(t, a.client, "GET", a.url+"/api/memory?q="+query, "")
		var list []struct{ Path string }
		if err := json.Unmarshal([]byte(out), &list); err != nil {
			t.Fatal(err)
		}
		if len(list) != want {
			t.Errorf("search %q found %d notes, want %d", query, len(list), want)
		}
	}
}

func TestMemoryPostRefusesWhatTheToolRefuses(t *testing.T) {
	a := start(t, unusedProviderURL)
	tooLong := strings.Repeat("x", 16<<10+1)
	for name, body := range map[string]string{
		"outside memories": `{"path":"/etc/passwd","body":"x"}`,
		"no file name":     `{"path":"/memories/","body":"x"}`,
		"parent segment":   `{"path":"/memories/../x.md","body":"x"}`,
		"note too long":    `{"path":"/memories/a.md","body":"` + tooLong + `"}`,
		"not JSON":         `nope`,
	} {
		if status, _ := request(t, a.client, "POST", a.url+"/api/memory", body); status != http.StatusBadRequest {
			t.Errorf("%s = %d, want 400", name, status)
		}
	}
	var n int
	if err := a.db.Read.QueryRow(`SELECT COUNT(*) FROM memory_notes`).Scan(&n); err != nil || n != 0 {
		t.Errorf("%d notes stored, %v, want 0", n, err)
	}
}
