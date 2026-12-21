package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"omnishare/internal/model"
)

func TestLANChangeShowsPendingUntilRestart(t *testing.T) {
	a := newWorkspaceFixture(t, "A")
	status, p, _ := wsCall(t, a, "PUT", "/api/v1/config", map[string]any{"allow_lan": true, "listen_address": "0.0.0.0"}, "")
	if status != 200 {
		t.Fatalf("save LAN: %v", p)
	}
	c := p["data"].(map[string]any)
	if c["allow_lan"] != true || c["active_lan"] != false || c["network_restart_required"] != true {
		t.Fatal("pending LAN presented as active")
	}
	restarted := New(a.s.store, a.cfg)
	w := httptest.NewRecorder()
	restarted.getConfig(w, nil)
	var res struct{ Data map[string]any }
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil || res.Data["active_lan"] != true || res.Data["network_restart_required"] != false {
		t.Fatal("restart did not activate LAN")
	}
}

func TestNoteVersionConflictAcrossPeers(t *testing.T) {
	a, b := newWorkspaceFixture(t, "A"), newWorkspaceFixture(t, "B")
	wsBind(t, a, b, "")
	_, p, _ := wsCall(t, b, "POST", "/api/v1/notes", map[string]string{"content": "original"}, "")
	n := p["data"].(map[string]any)
	id := n["id"].(string)
	path := "/api/v1/notes/" + id
	if status, _, _ := wsCall(t, b, "PUT", path, map[string]string{"content": "unversioned"}, ""); status != 428 {
		t.Fatalf("missing version: %d", status)
	}
	start := make(chan struct{})
	codes := make(chan int, 2)
	for _, client := range []*workspaceFixture{a, b} {
		go func() {
			uri := path
			if client == a {
				uri = "/api/v1/notes/" + qualifyID(b.cfg.Get().NodeID, id)
			}
			<-start
			// Always signal completion even on an HTTP transport failure.
			code := 0
			defer func() { codes <- code }()
			code, _, _ = wsCall(t, client, "PUT", uri, map[string]any{"content": client.cfg.Get().NodeName, "expected_updated_at": n["updated_at"]}, "")
		}()
	}
	close(start)
	x, y := <-codes, <-codes
	if min(x, y) != 200 || max(x, y) != 409 {
		t.Fatalf("simultaneous saves: %d %d", x, y)
	}
	if status, _, _ := wsCall(t, a, "PUT", "/api/v1/notes/"+qualifyID(b.cfg.Get().NodeID, id), map[string]any{"pinned": true, "expected_updated_at": n["updated_at"]}, ""); status != 409 {
		t.Fatalf("remote stale metadata update: %d", status)
	}
	now, err := b.s.store.GetNote(id)
	if err != nil || now.Pinned || now.Content == "original" {
		t.Fatalf("stale mutation changed a saved note: %v", err)
	}
}

func TestWorkspaceLargeNotesPreviewAndRead(t *testing.T) {
	a, b := newWorkspaceFixture(t, "A"), newWorkspaceFixture(t, "B")
	wsBind(t, a, b, "")
	body := strings.Repeat("文", 128*1024)
	for i := range 12 {
		date := time.Unix(int64(i+1), 0).UTC()
		if err := b.s.store.CreateNote(model.QuickNote{ID: fmt.Sprintf("n%d", i), Content: body, CreatedAt: date, UpdatedAt: date}); err != nil {
			t.Fatal(err)
		}
	}
	status, p, h := wsCall(t, a, "GET", "/api/v1/notes?scope=all", nil, "")
	if status != 200 || h.Get("X-Total-Count") != "12" || p["workspace"].(map[string]any)["partial"] != false {
		t.Fatalf("incomplete response: %d %q %v", status, h.Get("X-Total-Count"), p["workspace"])
	}
	list := p["data"].([]any)
	if len(list) != 12 {
		t.Fatalf("got %d results", len(list))
	}
	for _, raw := range list {
		item := raw.(map[string]any)
		if item["content_preview"] != true || item["content"] != body[:2046] || item["source_online"] != true {
			t.Fatal("invalid UTF-8 preview or offline source")
		}
	}
	id := list[11].(map[string]any)["id"].(string)
	status, p, _ = wsCall(t, a, "GET", "/api/v1/notes/"+id+"/manage", nil, "")
	if status != 200 || p["data"].(map[string]any)["content"] != body {
		t.Fatal("oldest note did not open in full")
	}
}

func TestWorkspaceMergesSourcePagesBeyondTenThousand(t *testing.T) {
	a := newWorkspaceFixture(t, "A")
	b := newWorkspaceFixture(t, "B")
	wsBind(t, a, b, "")
	if err := b.s.store.CreateNote(model.QuickNote{ID: "pinned", Content: "first", Pinned: true}); err != nil {
		t.Fatal(err)
	}
	// Provide sorted source pages without creating ten thousand files on disk.
	const count = 10003
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start, limit := pageBounds(r)
		rows := []map[string]any{}
		for i := start; i < min(start+limit, count); i++ {
			rows = append(rows, map[string]any{"id": strconv.Itoa(i), "updated_at": time.Unix(int64(count-i), 0).UTC()})
		}
		w.Header().Set("X-Total-Count", strconv.Itoa(count))
		respond(w, 200, 0, "success", rows)
	})
	w := httptest.NewRecorder()
	a.s.aggregateWorkspace(w, httptest.NewRequest("GET", "/api/v1/notes?scope=all&offset=10000&limit=4", nil), next, "notes")
	var p struct {
		Data      []struct{ ID string }
		Workspace struct{ Partial bool }
	}
	if err := json.Unmarshal(w.Body.Bytes(), &p); err != nil || p.Workspace.Partial || w.Header().Get("X-Total-Count") != "10004" || len(p.Data) != 4 || p.Data[0].ID != "9999" || p.Data[3].ID != "10002" {
		t.Fatalf("bad end page: %+v %v", p, err)
	}
}

func TestWritingLimitsAndSignedUpdates(t *testing.T) {
	a, b := newWorkspaceFixture(t, "A"), newWorkspaceFixture(t, "B")
	wsBind(t, a, b, "")
	for _, resource := range []string{"notes", "pads"} {
		t.Run(resource, func(t *testing.T) {
			limit := maxNoteBytes
			body := map[string]any{}
			if resource == "pads" {
				limit = maxPadBytes
				body["title"] = "large"
			}
			base := "/api/v1/" + resource
			body["content"] = strings.Repeat("a", limit+1)
			if status, _, _ := wsCall(t, b, "POST", base, body, ""); status != 413 {
				t.Fatalf("oversized create: %d", status)
			}
			body["content"] = strings.Repeat("a", limit)
			status, packet, _ := wsCall(t, b, "POST", base, body, "")
			if status != 201 {
				t.Fatalf("create at limit: %d %v", status, packet["message"])
			}
			item := packet["data"].(map[string]any)
			if resource == "pads" {
				body["version"] = item["version"]
			} else {
				body["expected_updated_at"] = item["updated_at"]
			}
			path := base + "/" + qualifyID(b.cfg.Get().NodeID, item["id"].(string))
			body["content"] = strings.Repeat("<", 1200*1024)
			status, packet, _ = wsCall(t, a, "PUT", path, body, "")
			if status != 200 || packet["data"].(map[string]any)["content"] != body["content"] {
				t.Fatalf("signed escaped body: %d %v", status, packet["message"])
			}
			body["content"] = strings.Repeat("a", limit+1)
			if status, _, _ := wsCall(t, a, "PUT", path, body, ""); status != 413 {
				t.Fatalf("oversized remote update: %d", status)
			}
		})
	}
	if writingBodyLimit("PUT", "/api/v1/config") != maxJSONBody || writingBodyLimit("POST", "/api/v1/notes/bulk-move") != maxJSONBody {
		t.Fatal("unrelated body limit changed")
	}
}

func TestSQLiteNoteVersionConflict(t *testing.T) {
	_, h, _ := newSQLiteTestServer(t)
	created := request(t, h, "POST", "/api/v1/notes", strings.NewReader(`{"content":"original"}`), "", "application/json")
	n := decodeData[model.QuickNote](t, created)
	for i, status := range []int{200, 409} {
		payload := fmt.Sprintf(`{"content":"edit%d","expected_updated_at":%q}`, i, n.UpdatedAt.Format(time.RFC3339Nano))
		saved := request(t, h, "PUT", "/api/v1/notes/"+n.ID, strings.NewReader(payload), "", "application/json")
		if saved.Code != status {
			t.Fatalf("edit %d: %d %s", i, saved.Code, saved.Body.String())
		}
	}
	r := request(t, h, "GET", "/api/v1/notes/"+n.ID+"/manage", nil, "", "")
	if got := decodeData[model.QuickNote](t, r); got.Content != "edit0" {
		t.Fatal("SQLite stale write changed content")
	}
}

func TestLocalWorkspaceSkipsToRequestedWindow(t *testing.T) {
	a := newWorkspaceFixture(t, "A")
	for _, offset := range []int{219, 530} {
		next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start, _ := pageBounds(r)
			if start < offset {
				t.Errorf("reloaded earlier page %d for offset %d", start, offset)
			}
			entries := []map[string]any{}
			for i := 0; i < 425; i++ {
				entries = append(entries, map[string]any{"id": strconv.Itoa(i), "updated_at": time.Unix(int64(425-i), 0).UTC()})
			}
			respondPage(w, r, entries)
		})
		w := httptest.NewRecorder()
		a.s.aggregateWorkspace(w, httptest.NewRequest("GET", fmt.Sprintf("/api/v1/pads?scope=all&offset=%d&limit=500", offset), nil), next, "pads")
		items := decodeData[[]model.PadDocument](t, w)
		if w.Header().Get("X-Total-Count") != "425" || len(items) != max(0, 425-offset) || len(items) > 0 && (items[0].ID != "219" || items[len(items)-1].ID != "424") {
			t.Fatalf("local page total=%s, length=%d", w.Header().Get("X-Total-Count"), len(items))
		}
	}
}
