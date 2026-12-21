package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"omnishare/internal/model"
)

// Lists are federated once. A remote object has a stable, source-qualified ID;
// no database copies, transitive aggregation, or name-based deduplication.
type workspaceCache struct {
	Data  json.RawMessage
	At    time.Time
	Total int
}
type workspaceNode struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Online    bool      `json:"online"`
	Cached    bool      `json:"cached,omitempty"`
	Truncated bool      `json:"truncated,omitempty"`
	Error     string    `json:"error,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}
type sourceResult struct {
	node  workspaceNode
	data  json.RawMessage
	total int
}

var workspaceResources = map[string]bool{"dashboard": true, "notes": true, "files": true, "pads": true, "folders": true, "shares": true, "trash": true, "audit": true}
var qualifiedObject = regexp.MustCompile(`^(node-[0-9a-f]{20})~([A-Za-z0-9_-]{1,160})$`)

func qualifyID(node, id string) string {
	if node == "" || id == "" {
		return id
	}
	return node + "~" + id
}
func splitObject(id string) (string, string) {
	m := qualifiedObject.FindStringSubmatch(id)
	if m == nil {
		return "", id
	}
	return m[1], m[2]
}

type captureResponse struct {
	header   http.Header
	code     int
	body     bytes.Buffer
	overflow bool
}

func newCapture() *captureResponse             { return &captureResponse{header: http.Header{}, code: 200} }
func (c *captureResponse) Header() http.Header { return c.header }
func (c *captureResponse) WriteHeader(n int)   { c.code = n }
func (c *captureResponse) Write(b []byte) (int, error) {
	if c.body.Len()+len(b) > 16<<20 {
		c.overflow = true
		return 0, io.ErrShortBuffer
	}
	return c.body.Write(b)
}

func (s *Server) federated(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		segments := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		resource := ""
		if len(segments) >= 3 && segments[0] == "api" && segments[1] == "v1" {
			resource = segments[2]
		}
		if r.URL.Query().Get("scope") == "all" && len(segments) == 3 && workspaceResources[resource] && (r.Method == "GET" || (resource == "trash" && r.Method == "DELETE")) {
			s.protected(func(w http.ResponseWriter, r *http.Request) { s.aggregateWorkspace(w, r, next, resource) })(w, r)
			return
		}
		index := -1
		if len(segments) >= 4 && (resource == "notes" || resource == "files" || resource == "pads" || resource == "shares") {
			index = 3
		}
		if resource == "trash" && len(segments) >= 5 {
			index = 4
		}
		if len(segments) == 3 && segments[0] == "n" && segments[2] == "raw" {
			index = 1
		}
		if index >= 0 {
			node, id := splitObject(segments[index])
			if node != "" {
				segments[index] = id
				path := "/" + strings.Join(segments, "/")
				if q := r.URL.RawQuery; q != "" {
					path += "?" + q
				}
				s.protected(func(w http.ResponseWriter, r *http.Request) { s.proxyObject(w, r, node, path, nil) })(w, r)
				return
			}
		}
		if resource == "shares" && len(segments) == 3 && r.Method == "POST" {
			s.storageMu.RLock()
			folderWorkspace := s.storageState.Engine == "folder"
			s.storageMu.RUnlock()
			if folderWorkspace {
				next.ServeHTTP(w, r)
				return
			}
			body, err := io.ReadAll(io.LimitReader(r.Body, maxJSONBody+1))
			r.Body = io.NopCloser(bytes.NewReader(body))
			if err == nil && len(body) <= maxJSONBody {
				var data map[string]json.RawMessage
				if json.Unmarshal(body, &data) == nil {
					var id string
					_ = json.Unmarshal(data["object_id"], &id)
					node, object := splitObject(id)
					if node != "" {
						data["object_id"], _ = json.Marshal(object)
						replacement, _ := json.Marshal(data)
						s.protected(func(w http.ResponseWriter, r *http.Request) {
							s.proxyObject(w, r, node, r.URL.RequestURI(), replacement)
						})(w, r)
						return
					}
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

// Invalidating before and after an attempted mutation also covers uncertain
// network outcomes. An earlier list response must not repopulate a snapshot
// containing an object the user just changed or removed.
func (s *Server) invalidateWorkspaceCache(node string) {
	s.peers.mu.Lock()
	defer s.peers.mu.Unlock()
	s.peers.cacheEpoch++
	for key := range s.peers.cache {
		if strings.HasPrefix(key, node+"/") {
			delete(s.peers.cache, key)
		}
	}
}

func workspaceTimestamp(item map[string]interface{}, resource string) time.Time {
	field := "updated_at"
	if resource == "trash" {
		field = "deleted_at"
	}
	raw := stringField(item, field)
	if raw == "" {
		raw = stringField(item, "created_at")
	}
	stamp, _ := time.Parse(time.RFC3339Nano, raw)
	return stamp
}

func peerActionTimeout(method, path string) time.Duration {
	path = strings.SplitN(path, "?", 2)[0]
	if (method == http.MethodGet || method == http.MethodHead) &&
		strings.HasPrefix(path, "/api/v1/files/") &&
		(strings.HasSuffix(path, "/download") || strings.HasSuffix(path, "/stream")) {
		return 30 * time.Minute
	}
	return 18 * time.Second
}

func pagedSource(resource string) bool {
	return resource == "notes" || resource == "files" || resource == "pads"
}

func (s *Server) sourceData(ctx context.Context, r *http.Request, next http.Handler, resource string, p *peerBinding, start int) sourceResult {
	cfg := s.cfg.Get()
	node := workspaceNode{ID: cfg.NodeID, Name: cfg.NodeName, Online: true, UpdatedAt: time.Now().UTC()}
	if p != nil {
		node.ID = p.Identity.ID
		node.Name = peerDisplayName(*p)
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		s.invalidateWorkspaceCache(node.ID)
		defer s.invalidateWorkspaceCache(node.ID)
	}
	s.peers.mu.Lock()
	epoch := s.peers.cacheEpoch
	s.peers.mu.Unlock()
	q := r.URL.Query()
	q.Del("scope")
	q.Del("offset")
	q.Del("limit")
	pageSize := 500
	paged := pagedSource(resource)
	if paged {
		q.Set("offset", strconv.Itoa(start))
		pageSize = 200
	}
	if resource == "notes" {
		q.Set("preview", "1")
	}
	key := node.ID + "/" + resource + "?" + q.Encode()
	q.Set("scope", "local")
	items := []json.RawMessage{}
	var data json.RawMessage
	total := 0
	sourceBytes := 0
	var failure error
	revoked := false
	for offset := start; ; {
		q.Set("limit", strconv.Itoa(pageSize))
		q.Set("offset", strconv.Itoa(offset))
		path := "/api/v1/" + resource + "?" + q.Encode()
		var raw []byte
		status := 200
		var headers http.Header
		if p == nil {
			req := r.Clone(ctx)
			u, _ := url.Parse(path)
			req.URL = u
			rec := newCapture()
			next.ServeHTTP(rec, req)
			status, headers, raw = rec.code, rec.header, rec.body.Bytes()
			if rec.overflow {
				if paged && pageSize > 1 {
					pageSize /= 2
					continue
				}
				node.Truncated = true
				break
			}
		} else {
			resp, err := s.peerRequest(ctx, *p, r.Method, path, nil, nil)
			if err != nil {
				failure = err
				break
			}
			status, headers = resp.StatusCode, resp.Header
			raw, err = io.ReadAll(io.LimitReader(resp.Body, 16<<20+1))
			resp.Body.Close()
			if err != nil {
				failure = err
				break
			}
			if len(raw) > 16<<20 {
				// Peers predating previews can send a full page of large notes.
				if paged && pageSize > 1 {
					pageSize /= 2
					continue
				}
				node.Truncated = true
				break
			}
		}
		var packet struct {
			Code int             `json:"code"`
			Data json.RawMessage `json:"data"`
		}
		if status != 200 || json.Unmarshal(raw, &packet) != nil || packet.Code != 0 {
			if resource == "folders" && status == 404 {
				// Bound peer runs an older build without explicit folder metadata.
				break
			}
			if status == 401 {
				revoked = true
				failure = errors.New("设备绑定已失效或被撤销，请重新绑定")
			} else {
				failure = errors.New("设备服务返回异常（HTTP " + strconv.Itoa(status) + "）")
			}
			break
		}
		if resource == "dashboard" || r.Method != "GET" {
			data = packet.Data
			break
		}
		var page []json.RawMessage
		if json.Unmarshal(packet.Data, &page) != nil {
			failure = errors.New("invalid device list")
			break
		}
		reported, err := strconv.Atoi(headers.Get("X-Total-Count"))
		if err != nil || reported < 0 {
			reported = offset + len(page)
		}
		total = reported
		if len(page) > 0 {
			total = max(total, offset+len(page))
		}
		for _, item := range page {
			if resource == "notes" && len(item) > notePreviewBytes {
				// Limit legacy peer responses as well as current previews.
				var n model.QuickNote
				if err := json.Unmarshal(item, &n); err != nil {
					failure = err
					break
				}
				if len(n.Content) > notePreviewBytes {
					previewNote(&n)
					item, _ = json.Marshal(n)
				}
			}
			if sourceBytes+len(item) > 4<<20 {
				node.Truncated = !paged || len(items) == 0
				break
			}
			items = append(items, item)
			sourceBytes += len(item)
		}
		if len(page) == 0 && offset < total {
			node.Truncated = true
		}
		if paged || failure != nil || node.Truncated || total <= len(items) || len(page) == 0 {
			break
		}
		offset += len(page)
		if offset >= 10000 {
			node.Truncated = true
			break
		}
	}
	if data == nil && failure == nil {
		data, _ = json.Marshal(items)
		if total < len(items) {
			total = len(items)
		}
	}
	if failure == nil && !node.Truncated && r.Method == "GET" && len(data) <= 4<<20 {
		s.peers.mu.Lock()
		size := len(data)
		for _, entry := range s.peers.cache {
			size += len(entry.Data)
		}
		if len(s.peers.cache) >= 64 || size > 32<<20 {
			for k := range s.peers.cache {
				size -= len(s.peers.cache[k].Data)
				delete(s.peers.cache, k)
				if size <= 24<<20 && len(s.peers.cache) < 64 {
					break
				}
			}
		}
		if epoch == s.peers.cacheEpoch {
			s.peers.cache[key] = workspaceCache{Data: append([]byte(nil), data...), At: node.UpdatedAt, Total: total}
		}
		s.peers.mu.Unlock()
	}
	if failure != nil {
		node.Online = false
		node.Error = peerError(failure)
		if strings.Contains(failure.Error(), "设备") {
			node.Error = failure.Error()
		}
		if r.Method == "GET" && !revoked {
			s.peers.mu.Lock()
			cached, ok := s.peers.cache[key]
			s.peers.mu.Unlock()
			if ok && time.Since(cached.At) < 15*time.Minute {
				data = cached.Data
				total = cached.Total
				node.Cached = true
				node.UpdatedAt = cached.At
			}
		}
	}
	return sourceResult{node: node, data: data, total: total}
}
func (s *Server) aggregateWorkspace(w http.ResponseWriter, r *http.Request, next http.Handler, resource string) {
	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()
	peers := s.boundPeers()
	results := make([]sourceResult, len(peers)+1)
	offset, limit := pageBounds(r)
	start := 0
	if len(peers) == 0 && pagedSource(resource) {
		// No cross-device ordering to resolve. Skip directly to this window.
		start = offset
		offset = 0
	}
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				if i > 0 {
					results[i].node = workspaceNode{ID: peers[i-1].Identity.ID, Name: peerDisplayName(peers[i-1]), Error: "查询超时"}
				}
				return
			}
			defer func() { <-sem }()
			var p *peerBinding
			if i > 0 {
				p = &peers[i-1]
			}
			results[i] = s.sourceData(ctx, r, next, resource, p, start)
		}(i)
	}
	wg.Wait()
	var data any
	if resource == "dashboard" || r.Method != "GET" {
		stats := map[string]float64{}
		for _, result := range results {
			var one map[string]any
			if json.Unmarshal(result.data, &one) == nil {
				for k, v := range one {
					if n, ok := v.(float64); ok {
						stats[k] += n
					}
				}
			}
		}
		data = stats
	} else {
		page, total := s.mergeWorkspacePage(ctx, r, next, resource, peers, results, start, offset, limit)
		w.Header().Set("X-Total-Count", strconv.Itoa(total))
		data = page
	}
	nodes := make([]workspaceNode, len(results))
	partial := false
	for i, result := range results {
		nodes[i] = result.node
		partial = partial || !result.node.Online || result.node.Truncated
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": 0, "message": "success", "data": data, "workspace": map[string]interface{}{"partial": partial, "nodes": nodes, "local_node_id": s.cfg.Get().NodeID}})
}

func workspaceBefore(a, b map[string]any, resource string) bool {
	if resource == "notes" {
		left, _ := a["pinned"].(bool)
		right, _ := b["pinned"].(bool)
		if left != right {
			return left
		}
	}
	left, right := workspaceTimestamp(a, resource), workspaceTimestamp(b, resource)
	if left.Equal(right) {
		return stringField(a, "id")+stringField(a, "source_node_id") < stringField(b, "id")+stringField(b, "source_node_id")
	}
	return left.After(right)
}

// The note, file and document lists are sorted at their source. Keep just one
// page per device, and fetch a successor only when it can affect this window.
func (s *Server) mergeWorkspacePage(ctx context.Context, r *http.Request, next http.Handler, resource string, peers []peerBinding, results []sourceResult, start, offset, limit int) ([]map[string]any, int) {
	pages := make([][]map[string]any, len(results))
	consumed := make([]int, len(results))
	load := func(i int, result sourceResult) {
		if len(result.data) == 0 {
			return
		}
		var list []map[string]any
		if json.Unmarshal(result.data, &list) != nil {
			results[i].node.Truncated = true
			return
		}
		for _, item := range list {
			tagItem(item, result.node, i > 0)
		}
		sort.SliceStable(list, func(a, b int) bool { return workspaceBefore(list[a], list[b], resource) })
		pages[i] = list
	}
	total := 0
	for i, result := range results {
		load(i, result)
		consumed[i] = start
		results[i].data = nil
		if pagedSource(resource) {
			total += result.total
		} else {
			total += len(pages[i])
		}
	}
	page := make([]map[string]any, 0, limit)
	if offset >= total {
		return page, total
	}
	for len(page) < limit {
		best := -1
		for i, list := range pages {
			if len(list) > 0 && (best < 0 || workspaceBefore(list[0], pages[best][0], resource)) {
				best = i
			}
		}
		if best < 0 {
			break
		}
		if offset > 0 {
			offset--
		} else {
			page = append(page, pages[best][0])
		}
		pages[best] = pages[best][1:]
		consumed[best]++
		result := &results[best]
		if !pagedSource(resource) || len(page) == limit || len(pages[best]) > 0 || consumed[best] >= result.total || result.node.Truncated {
			continue
		}
		if ctx.Err() != nil {
			result.node.Truncated = true
			continue
		}
		var peer *peerBinding
		if best > 0 {
			peer = &peers[best-1]
		}
		more := s.sourceData(ctx, r, next, resource, peer, consumed[best])
		changed := result.total != more.total || more.node.Cached != result.node.Cached
		if !more.node.Online || more.node.Truncated {
			result.node = more.node
		}
		if changed {
			result.node.Truncated = true
			continue
		}
		load(best, more)
		if len(pages[best]) == 0 {
			result.node.Truncated = true
		}
	}
	return page, total
}

func stringField(item map[string]interface{}, key string) string {
	value, _ := item[key].(string)
	return value
}
func tagItem(item map[string]interface{}, node workspaceNode, remote bool) {
	if remote {
		for _, key := range []string{"id", "object_id"} {
			if value := stringField(item, key); value != "" {
				item[key] = qualifyID(node.ID, value)
			}
		}
	}
	item["source_node_id"] = node.ID
	item["source_node_name"] = node.Name
	item["source_online"] = node.Online
	item["source_updated_at"] = node.UpdatedAt
}
func (s *Server) proxyObject(w http.ResponseWriter, r *http.Request, id, path string, replacement []byte) {
	if r.Header.Get("X-OmniShare-Peer") != "" {
		respond(w, 403, 403, "transitive workspace access is not allowed", nil)
		return
	}
	p, ok := s.boundPeer(id)
	if !ok {
		respond(w, 404, 404, "设备未绑定或已解绑", nil)
		return
	}
	route := strings.SplitN(path, "?", 2)[0]
	if !peerContentPath(route) || strings.HasSuffix(route, "/finish-transfer") {
		respond(w, 400, 400, "unsupported remote action", nil)
		return
	}
	body := replacement
	var err error
	if body == nil && r.Body != nil {
		limit := writingBodyLimit(r.Method, route)
		body, err = io.ReadAll(io.LimitReader(r.Body, int64(limit)+1))
		if err != nil || len(body) > limit {
			respond(w, 413, 413, "request is too large", nil)
			return
		}
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		s.invalidateWorkspaceCache(id)
		defer s.invalidateWorkspaceCache(id)
	}
	ctx, cancel := context.WithTimeout(r.Context(), peerActionTimeout(r.Method, path))
	defer cancel()
	resp, err := s.peerRequest(ctx, p, r.Method, path, body, r.Header)
	if err != nil {
		respond(w, 502, 502, "远端操作未确认："+peerError(err), nil)
		return
	}
	if resp.StatusCode == 401 {
		resp.Body.Close()
		respond(w, 424, 424, "对方已撤销绑定，请重新绑定此设备", nil)
		return
	}
	if !strings.Contains(resp.Header.Get("Content-Type"), "application/json") {
		allowLongTransfer(w)
		relayPeerResponse(w, resp)
		return
	}
	defer resp.Body.Close()
	var packet map[string]interface{}
	responseLimit := max(16<<20, writingBodyLimit(http.MethodPut, route))
	if json.NewDecoder(io.LimitReader(resp.Body, int64(responseLimit))).Decode(&packet) != nil {
		respond(w, 502, 502, "invalid peer response", nil)
		return
	}
	if item, ok := packet["data"].(map[string]interface{}); ok {
		tagItem(item, workspaceNode{ID: id, Name: peerDisplayName(p), Online: true, UpdatedAt: time.Now().UTC()}, true)
		if strings.HasSuffix(strings.SplitN(path, "?", 2)[0], "/ticket") && resp.StatusCode < 300 {
			u, e := url.Parse(stringField(item, "url"))
			if e != nil || !strings.HasPrefix(u.Path, "/media/") || u.RawQuery != "" {
				respond(w, 502, 502, "invalid remote media ticket", nil)
				return
			}
			token, e := s.signValue(peerMedia{Peer: id, Path: u.Path, Expires: time.Now().Add(9 * time.Minute).Unix()})
			if e != nil {
				respond(w, 500, 500, "ticket error", nil)
				return
			}
			item["url"] = "/peer-media/" + token
		}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(resp.StatusCode)
	_ = json.NewEncoder(w).Encode(packet)
}

type peerMedia struct {
	Peer    string `json:"peer"`
	Path    string `json:"path"`
	Expires int64  `json:"expires"`
}

func (s *Server) servePeerMedia(w http.ResponseWriter, r *http.Request) {
	var ticket peerMedia
	if s.verifySignedValue(r.PathValue("ticket"), &ticket) != nil || time.Now().Unix() >= ticket.Expires || !strings.HasPrefix(ticket.Path, "/media/") || strings.ContainsAny(strings.TrimPrefix(ticket.Path, "/media/"), "/?#\\") {
		http.Error(w, "media ticket expired", http.StatusGone)
		return
	}
	p, ok := s.boundPeer(ticket.Peer)
	if !ok {
		http.Error(w, "device unbound", http.StatusGone)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Minute)
	defer cancel()
	resp, err := s.peerRequest(ctx, p, r.Method, ticket.Path, nil, r.Header)
	if err != nil {
		http.Error(w, "remote file temporarily unavailable", http.StatusBadGateway)
		return
	}
	allowLongTransfer(w)
	relayPeerResponse(w, resp)
}
