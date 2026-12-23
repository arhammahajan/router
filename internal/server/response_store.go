package server

import (
	"bytes"
	"container/list"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/arhammahajan/router/internal/config"
	"github.com/arhammahajan/router/internal/protocol"
)

// responseStore keeps recent Responses API answers of translated routes, so
// that previous_response_id works although the upstream has no such state.
// Native routes are not recorded: their upstream keeps its own state.
//
// It holds prompts and answers, so it exists only when
// server.response_store_ttl is set, lives in memory, and shows an entry only
// to the client key that created it.
type responseStore struct {
	mu      sync.Mutex
	ttl     time.Duration
	max     int64
	size    int64
	entries map[string]*list.Element // of *storedResponse, by owner and ID
	order   *list.List               // oldest first
	now     func() time.Time
}

type storedResponse struct {
	key     string
	input   []json.RawMessage // everything the model saw, earlier turns included
	output  []json.RawMessage
	body    []byte
	size    int64
	expires time.Time
}

func newResponseStore(cfg config.Server) *responseStore {
	if cfg.ResponseStoreTTL <= 0 {
		return nil
	}
	return &responseStore{ttl: time.Duration(cfg.ResponseStoreTTL * float64(time.Second)), max: cfg.ResponseStoreMaxBytes,
		entries: map[string]*list.Element{}, order: list.New(), now: time.Now}
}

func storeKey(r *http.Request, id string) string {
	return config.KeyFingerprint(firstClientKey(r)) + "/" + id
}

func (s *responseStore) get(key string) *storedResponse {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expire()
	if e, ok := s.entries[key]; ok {
		return e.Value.(*storedResponse)
	}
	return nil
}

func (s *responseStore) put(entry *storedResponse) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expire()
	s.drop(s.entries[entry.key])
	if entry.size > s.max {
		return
	}
	entry.expires = s.now().Add(s.ttl)
	s.entries[entry.key] = s.order.PushBack(entry)
	for s.size += entry.size; s.size > s.max; {
		s.drop(s.order.Front())
	}
}

func (s *responseStore) delete(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.drop(s.entries[key])
}

// expire and drop need mu. Entries share one TTL, so the oldest go first.
func (s *responseStore) expire() {
	for e := s.order.Front(); e != nil && !s.now().Before(e.Value.(*storedResponse).expires); e = s.order.Front() {
		s.drop(e)
	}
}

func (s *responseStore) drop(e *list.Element) {
	if e == nil {
		return
	}
	entry := s.order.Remove(e).(*storedResponse)
	delete(s.entries, entry.key)
	s.size -= entry.size
}

// responsesInput returns the input of a request body as a list of items.
func responsesInput(raw json.RawMessage) ([]json.RawMessage, bool) {
	var text string
	if json.Unmarshal(raw, &text) == nil && !isJSONNull(raw) {
		item, _ := json.Marshal(map[string]any{"type": "message", "role": "user", "content": text})
		return []json.RawMessage{item}, true
	}
	var items []json.RawMessage
	return items, json.Unmarshal(raw, &items) == nil
}

func isJSONNull(raw json.RawMessage) bool { return string(bytes.TrimSpace(raw)) == "null" }

// continueStored replaces a previous_response_id that this router issued with
// the conversation it stands for. Unknown IDs are left for the upstream.
func (s *responseStore) continueStored(r *http.Request, body []byte) []byte {
	var top map[string]json.RawMessage
	var id string
	if s == nil || json.Unmarshal(body, &top) != nil || json.Unmarshal(top["previous_response_id"], &id) != nil || id == "" {
		return body
	}
	previous := s.get(storeKey(r, id))
	input, ok := responsesInput(top["input"])
	if previous == nil || !ok {
		return body
	}
	top["input"], _ = json.Marshal(slices.Concat(previous.input, replayable(previous.output), input))
	delete(top, "previous_response_id")
	out, err := json.Marshal(top)
	if err != nil {
		return body
	}
	return out
}

// replayable drops reasoning items: a translated upstream cannot verify them.
func replayable(items []json.RawMessage) []json.RawMessage {
	var out []json.RawMessage
	for _, item := range items {
		var probe struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(item, &probe) == nil && probe.Type != "reasoning" {
			out = append(out, item)
		}
	}
	return out
}

// record prepares a translated request for storage. It returns the body with
// the store flag resolved, a writer that watches the answer, and a function
// to call when the answer is complete.
func (s *responseStore) record(w http.ResponseWriter, r *http.Request, body []byte) (http.ResponseWriter, []byte, func(), *protocol.RouterError) {
	keep := func() {}
	var top map[string]json.RawMessage
	if s == nil || json.Unmarshal(body, &top) != nil {
		return w, body, keep, nil
	}
	var id string
	if json.Unmarshal(top["previous_response_id"], &id) == nil && id != "" {
		return w, body, keep, &protocol.RouterError{Status: 400, Code: "previous_response_not_found",
			Msg: fmt.Sprintf("Previous response with id '%s' not found.", sanitizeRejectedModel(id))}
	}
	store := true // the API's default
	if raw, ok := top["store"]; ok && !isJSONNull(raw) && json.Unmarshal(raw, &store) != nil {
		return w, body, keep, nil // malformed; the decoder reports it
	}
	input, ok := responsesInput(top["input"])
	if !store || !ok {
		return w, body, keep, nil
	}
	if _, has := top["store"]; has {
		delete(top, "store") // honored here, so not a translation loss
		body, _ = json.Marshal(top)
	}
	watch := &responseWatcher{ResponseWriter: w, limit: s.max}
	return watch, body, func() {
		answer := watch.result()
		var fields struct {
			ID     string            `json:"id"`
			Output []json.RawMessage `json:"output"`
		}
		if json.Unmarshal(answer, &fields) != nil || fields.ID == "" {
			return
		}
		size := int64(len(answer))
		for _, item := range input {
			size += int64(len(item))
		}
		s.put(&storedResponse{key: storeKey(r, fields.ID), input: input, output: fields.Output, body: answer, size: size})
	}, nil
}

// responseWatcher passes an answer through and keeps the final response
// object: the whole body, or the terminal event of a stream.
type responseWatcher struct {
	http.ResponseWriter
	limit  int64
	status int
	sse    bool
	buf    []byte
	final  []byte
	failed bool
}

func (c *responseWatcher) Unwrap() http.ResponseWriter { return c.ResponseWriter }

func (c *responseWatcher) WriteHeader(code int) {
	if c.status == 0 && !isInterimStatus(code) {
		c.status = code
		c.sse = upstreamMediaType(c.Header().Get("Content-Type")) == "text/event-stream"
	}
	c.ResponseWriter.WriteHeader(code)
}

func (c *responseWatcher) Write(p []byte) (int, error) {
	if c.status == 0 {
		c.WriteHeader(200)
	}
	n, err := c.ResponseWriter.Write(p)
	if c.status != 200 || c.failed || err != nil {
		c.failed = true
		return n, err
	}
	c.buf = append(c.buf, p...)
	for c.sse {
		frame, rest, ok := bytes.Cut(c.buf, []byte("\n\n"))
		if !ok {
			break
		}
		c.buf = rest
		c.frame(frame)
	}
	if int64(len(c.buf)) > c.limit {
		c.failed, c.buf = true, nil
	}
	return n, err
}

func (c *responseWatcher) frame(frame []byte) {
	for _, line := range strings.Split(string(frame), "\n") {
		data, ok := strings.CutPrefix(line, "data:")
		if !ok || !strings.Contains(data, `"response.completed"`) && !strings.Contains(data, `"response.incomplete"`) {
			continue
		}
		var event struct {
			Type     string          `json:"type"`
			Response json.RawMessage `json:"response"`
		}
		if json.Unmarshal([]byte(data), &event) == nil && (event.Type == "response.completed" || event.Type == "response.incomplete") {
			c.final = event.Response
		}
	}
}

func (c *responseWatcher) result() []byte {
	if c.failed || c.status != 200 {
		return nil
	}
	if c.sse {
		return c.final
	}
	return c.buf
}

// serveStoredResponse answers retrieve, delete, cancel and input_items for a
// response this router stored. It reports false for any other response.
func (s *Server) serveStoredResponse(w http.ResponseWriter, r *http.Request) bool {
	rest, ok := resourcePath(r.URL.EscapedPath())
	parts := strings.Split(strings.TrimSuffix(rest, "/"), "/")
	if s.responses == nil || !ok || len(parts) < 2 || len(parts) > 3 || !s.authed(r) {
		return false
	}
	key := storeKey(r, parts[1])
	entry := s.responses.get(key)
	if entry == nil {
		return false
	}
	action := r.Method
	if len(parts) == 3 {
		action += " " + parts[2]
	}
	switch action {
	case http.MethodGet:
		s.writeJSON(w, 200, entry.body)
	case http.MethodDelete:
		s.responses.delete(key)
		body, _ := json.Marshal(map[string]any{"id": parts[1], "object": "response", "deleted": true})
		s.writeJSON(w, 200, body)
	case http.MethodPost + " cancel":
		s.writeResponsesError(w, protocol.RouterError{Status: 400, Code: protocol.CodeInvalidRequest,
			Msg: "Only background responses can be cancelled"})
	case http.MethodGet + " input_items":
		s.writeJSON(w, 200, inputItemsPage(parts[1], entry.input, r.URL.Query().Get("order") == "asc"))
	default:
		return false
	}
	return true
}

// inputItemsPage lists every input item on one page, newest first by default.
func inputItemsPage(id string, input []json.RawMessage, ascending bool) []byte {
	items := make([]map[string]json.RawMessage, 0, len(input))
	for i, raw := range input {
		var item map[string]json.RawMessage
		if json.Unmarshal(raw, &item) != nil || item == nil {
			continue
		}
		if item["id"] == nil {
			item["id"], _ = json.Marshal(fmt.Sprintf("item_%s_%d", strings.TrimPrefix(id, "resp_"), i))
		}
		items = append(items, item)
	}
	if !ascending {
		slices.Reverse(items)
	}
	page := map[string]any{"object": "list", "data": items, "has_more": false, "first_id": nil, "last_id": nil}
	if len(items) > 0 {
		page["first_id"], page["last_id"] = items[0]["id"], items[len(items)-1]["id"]
	}
	body, _ := json.Marshal(page)
	return body
}
