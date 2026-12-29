//go:build !assistant_shard || assistant_todo

package assistant

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
)

func TestTodoConversationIDAndWaitingHTTP(t *testing.T) {
	todoStores(t, func(t *testing.T, e *todoEnv, _ *db.DB) {
		create := func(body string) (int, Todo, map[string]any) {
			rec := e.do("POST", "/api/v1/todos", body)
			var parsed struct {
				Todo Todo `json:"todo"`
			}
			var raw map[string]any
			_ = json.Unmarshal(rec.Body.Bytes(), &parsed)
			_ = json.Unmarshal(rec.Body.Bytes(), &raw)
			return rec.Code, parsed.Todo, raw
		}
		code, t1, _ := create(`{"title":"Cross-dir item A","direction_id":"dir_alpha","conversation_id":"  conv_room_1  ","waiting_kind":"owner_decision","waiting_on":"Approve schema cutover"}`)
		if code != http.StatusOK || t1.ConversationID != "conv_room_1" || t1.DirectionID != "dir_alpha" ||
			t1.WaitingKind != db.WaitingKindOwnerDecision || t1.WaitingOn != "Approve schema cutover" || t1.Origin != "" {
			t.Fatalf("create #1: code=%d todo=%+v", code, t1)
		}
		code, t2, _ := create(`{"title":"Cross-dir item B","direction_id":"dir_beta","conversation_id":"conv_room_1","waiting_kind":"external","waiting_on":"Wait for partner API key"}`)
		if code != http.StatusOK || t2.ConversationID != "conv_room_1" || t2.DirectionID != "dir_beta" ||
			t2.WaitingKind != db.WaitingKindExternal || t2.WaitingOn != "Wait for partner API key" {
			t.Fatalf("create #2: code=%d todo=%+v", code, t2)
		}
		code, tPlain, rawPlain := create(`{"title":"Plain item"}`)
		if code != http.StatusOK {
			t.Fatalf("create plain: code=%d", code)
		}
		if todoMap, _ := rawPlain["todo"].(map[string]any); todoMap != nil {
			for _, omitted := range []string{"conversation_id", "waiting_kind", "waiting_on"} {
				if _, exists := todoMap[omitted]; exists {
					t.Fatalf("plain todo unexpectedly emitted %q: %+v", omitted, todoMap)
				}
			}
		}
		tooLong := strings.Repeat("x", db.MaxTodoWaitingOnLen+1)
		for _, bad := range []string{
			`{"title":"Bad wait kind","waiting_kind":"bogus"}`,
			`{"title":"Orphan waiting_on","waiting_on":"Alice"}`,
			`{"title":"Too long","waiting_kind":"external","waiting_on":"` + tooLong + `"}`,
		} {
			if rec := e.do("POST", "/api/v1/todos", bad); rec.Code != http.StatusBadRequest {
				t.Fatalf("invalid POST %s: status=%d body=%s", bad, rec.Code, rec.Body.String())
			}
		}
		rec := e.must("GET", "/api/v1/todos?conversation_id=conv_room_1", "")
		if rev := rec.Header().Get(assistantwire.TodoRevisionHeader); rev != "" {
			t.Fatalf("filtered list should not set %s, got %q", assistantwire.TodoRevisionHeader, rev)
		}
		var listRes struct {
			Todos []Todo `json:"todos"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &listRes); err != nil || len(listRes.Todos) != 2 {
			t.Fatalf("conversation_id filter: err=%v rows=%+v", err, listRes.Todos)
		}
		rec = e.must("GET", "/api/v1/todos?conversation_id=conv_room_1&waiting_kind=external", "")
		listRes.Todos = nil
		if err := json.Unmarshal(rec.Body.Bytes(), &listRes); err != nil || len(listRes.Todos) != 1 || listRes.Todos[0].ID != t2.ID {
			t.Fatalf("combined filter: err=%v rows=%+v want [%s]", err, listRes.Todos, t2.ID)
		}
		if rec = e.must("GET", "/api/v1/todos?conversation_id=conv_none", ""); !strings.Contains(rec.Body.String(), `"todos":[]`) {
			t.Fatalf("empty filtered result should encode todos as []: %s", rec.Body.String())
		}
		if rec := e.do("GET", "/api/v1/todos?waiting_kind=invalid", ""); rec.Code != http.StatusBadRequest {
			t.Fatalf("invalid waiting_kind query: status=%d body=%s", rec.Code, rec.Body.String())
		}
		rec = e.must("GET", "/api/v1/todos/"+t1.ID, "")
		var detail struct {
			Todo Todo `json:"todo"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil || detail.Todo.ConversationID != "conv_room_1" ||
			detail.Todo.WaitingKind != db.WaitingKindOwnerDecision || detail.Todo.WaitingOn != "Approve schema cutover" {
			t.Fatalf("GET detail: err=%v todo=%+v", err, detail.Todo)
		}
		patch := func(id, body string, want int) {
			t.Helper()
			if rec := e.do("PATCH", "/api/v1/todos/"+id, body); rec.Code != want {
				t.Fatalf("PATCH %s %s: status=%d want %d body=%s", id, body, rec.Code, want, rec.Body.String())
			}
		}
		patch(t1.ID, `{"waiting_on":"Approve v2"}`, http.StatusOK)
		if got1, _ := e.todo(t1.ID); got1.WaitingKind != db.WaitingKindOwnerDecision || got1.WaitingOn != "Approve v2" {
			t.Fatalf("after PATCH waiting_on: %+v", got1)
		}
		patch(t1.ID, `{"waiting_kind":""}`, http.StatusOK)
		if got1, _ := e.todo(t1.ID); got1.WaitingKind != "" || got1.WaitingOn != "" {
			t.Fatalf("clearing waiting_kind should clear waiting_on: %+v", got1)
		}
		patch(t1.ID, `{"waiting_on":"Orphan"}`, http.StatusBadRequest)
		patch(t2.ID, `{"waiting_kind":"","waiting_on":"Conflict"}`, http.StatusBadRequest)
		patch(tPlain.ID, `{"conversation_id":"conv_room_2","waiting_kind":"owner_action","waiting_on":"Run deployment script"}`, http.StatusOK)
		if gotPlain, _ := e.todo(tPlain.ID); gotPlain.ConversationID != "conv_room_2" || gotPlain.WaitingKind != db.WaitingKindOwnerAction || gotPlain.WaitingOn != "Run deployment script" {
			t.Fatalf("after PATCH plain: %+v", gotPlain)
		}
		patch(tPlain.ID, `{"conversation_id":""}`, http.StatusOK)
		if gotPlain, _ := e.todo(tPlain.ID); gotPlain.ConversationID != "" {
			t.Fatalf("conversation_id not cleared: %+v", gotPlain)
		}
	})
}

func TestTodoConversationIDAndWaitingTools(t *testing.T) {
	todoStores(t, func(t *testing.T, e *todoEnv, _ *db.DB) {
		setSettings(t, e.s, func(v *Settings) { v.Leaders = []string{"dir_a", "dir_b"} })
		res1, err := e.tool("todo_create", map[string]any{"title": "Self-bound room task", "direction_id": "dir_a", "conversation_id": "self", "waiting_kind": "owner_decision", "waiting_on": "Pick option A or B"})
		if err != nil || !strings.Contains(res1, "conv conv1") || !strings.Contains(res1, "waiting(owner_decision): Pick option A or B") || !strings.Contains(res1, "\nStatus the owner sees: Not started") {
			t.Fatalf("todo_create self: %s %v", res1, err)
		}
		id1 := idIn(t, res1)
		if got1, ok := e.todo(id1); !ok || got1.ConversationID != "conv1" || got1.DirectionID != "dir_a" ||
			got1.WaitingKind != db.WaitingKindOwnerDecision || got1.WaitingOn != "Pick option A or B" {
			t.Fatalf("stored #1: %+v", got1)
		}
		res2, err := e.tool("todo_create", map[string]any{"title": "Second room task", "direction_id": "dir_b", "conversation_id": "conv1", "waiting_kind": "external", "waiting_on": "Waiting on CI green"})
		if err != nil || !strings.Contains(res2, "\nStatus the owner sees: Waiting · Waiting on CI green") { // the Tasks row wording (#27352, #27785)
			t.Fatalf("todo_create #2: %s %v", res2, err)
		}
		id2 := idIn(t, res2)
		res3, err := e.tool("todo_create", map[string]any{"title": "Other room task", "conversation_id": "conv_other", "status": "waiting for the deploy"})
		if err != nil || !strings.Contains(res3, "\nNot saved (this tool has no such field): status.") { // said, never dropped unsaid
			t.Fatalf("todo_create #3: %s %v", res3, err)
		}
		id3 := idIn(t, res3)
		if _, err := e.tool("todo_create", map[string]any{"title": "Invalid", "waiting_on": "orphan"}); err == nil {
			t.Fatal("expected error for waiting_on without waiting_kind")
		}
		if listSelf, err := e.tool("todo_list", map[string]any{"conversation_id": "self"}); err != nil || !strings.Contains(listSelf, id1) || !strings.Contains(listSelf, id2) || strings.Contains(listSelf, id3) {
			t.Fatalf("todo_list self: %s %v", listSelf, err)
		}
		if listWait, err := e.tool("todo_list", map[string]any{"conversation_id": "conv1", "waiting_kind": "external"}); err != nil || strings.Contains(listWait, id1) || !strings.Contains(listWait, id2) {
			t.Fatalf("todo_list waiting_kind: %s %v", listWait, err)
		}
		if detail, err := e.tool("todo_get", map[string]any{"id": id1}); err != nil || !strings.Contains(detail, "conversation_id: conv1") || !strings.Contains(detail, "waiting: owner_decision — Pick option A or B") {
			t.Fatalf("todo_get: %s %v", detail, err)
		}
		if res, err := e.tool("todo_update", map[string]any{"id": id1, "waiting_on": "Pick option C", "state": "waiting"}); err != nil || !strings.Contains(res, "\nStatus the owner sees: Not started\nNot saved (this tool has no such field): state.") {
			t.Fatalf("todo_update waiting_on: %s %v", res, err)
		}
		if got, _ := e.todo(id1); got.WaitingOn != "Pick option C" || got.WaitingKind != db.WaitingKindOwnerDecision {
			t.Fatalf("after todo_update waiting_on: %+v", got)
		}
		if _, err := e.tool("todo_update", map[string]any{"id": id1, "waiting_kind": ""}); err != nil {
			t.Fatalf("todo_update clear waiting_kind: %v", err)
		}
		if got, _ := e.todo(id1); got.WaitingKind != "" || got.WaitingOn != "" {
			t.Fatalf("after todo_update clear waiting_kind: %+v", got)
		}
		if _, err := e.tool("todo_update", map[string]any{"id": id1, "waiting_on": "Should fail"}); err == nil {
			t.Fatal("expected error setting waiting_on after waiting_kind was cleared")
		}
		if _, err := e.tool("todo_update", map[string]any{"id": id3, "conversation_id": "self"}); err != nil {
			t.Fatalf("todo_update conversation_id self: %v", err)
		}
		if got, _ := e.todo(id3); got.ConversationID != "conv1" {
			t.Fatalf("after todo_update conversation_id self: %+v", got)
		}
		if _, err := e.tool("todo_update", map[string]any{"id": id3, "conversation_id": ""}); err != nil {
			t.Fatalf("todo_update clear conversation_id: %v", err)
		}
		if got, _ := e.todo(id3); got.ConversationID != "" {
			t.Fatalf("after todo_update clear conversation_id: %+v", got)
		}
	})
}

// A wait saved through the HTTP edit is one saved on purpose, as todo_update's is: the same words as a wait a later
// review replaced are a new wait, so the next reconcile keeps them.
func TestTodoPatchSavedWaitIsNotTheReplacedOne(t *testing.T) {
	todoStores(t, func(t *testing.T, e *todoEnv, _ *db.DB) {
		ctx := context.Background()
		const sameWords = `{"waiting_kind":"external","waiting_on":"A delivery"}`
		// replacedWait makes a to-do whose outside wait the manager parked on and a later review replaced; that
		// review's own wait has ended (state empty), as after the owner's answer and before the next sweep.
		replacedWait := func(title string) string {
			t.Helper()
			var made struct {
				Todo Todo `json:"todo"`
			}
			rec := e.must("POST", "/api/v1/todos", `{"title":"`+title+`","waiting_kind":"external","waiting_on":"A delivery"}`)
			if err := json.Unmarshal(rec.Body.Bytes(), &made); err != nil || made.Todo.ID == "" {
				t.Fatalf("create %s: %v %s", title, err, rec.Body.String())
			}
			at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
			if _, _, err := e.s.updateSupervision(ctx, made.Todo.ID, func(v *Supervision) bool {
				v.State = ""
				v.Reviews = []TaskReview{
					{At: at, Verdict: reviewParked, By: todoWaitReviewBy, Reason: "A delivery", WaitingOn: parkExternalEvent},
					{At: at.Add(time.Minute), Verdict: reviewParked, Reason: "waiting on receiver", WaitingOn: parkSomeoneElse},
				}
				return true
			}); err != nil {
				t.Fatal(err)
			}
			return made.Todo.ID
		}
		replaced := func(id string) bool {
			cur, _ := e.todo(id)
			_, is := replacedWaitPark(cur)
			return is
		}
		dealt := func(id string) bool { // whether the automatic park was marked as dealt with
			cur, _ := e.todo(id)
			return cur.Supervision != nil && slices.ContainsFunc(cur.Supervision.Reviews, func(r TaskReview) bool {
				return r.By == todoWaitReviewBy && !r.WaitReplacedAt.IsZero()
			})
		}
		kept := func(id string) {
			t.Helper()
			cur, _ := e.todo(id)
			if got := e.s.reconcileUndispatchedWait(ctx, cur, time.Now()); got.WaitingKind != db.WaitingKindExternal || got.WaitingOn != "A delivery" {
				t.Fatalf("the saved wait was cleared: kind=%q on=%q", got.WaitingKind, got.WaitingOn)
			}
		}

		// The same words saved again while the replaced wait is still on the to-do.
		id := replacedWait("Parcel")
		if !replaced(id) {
			t.Fatal("setup: the wait should read as the one the later review replaced")
		}
		e.must("PATCH", "/api/v1/todos/"+id, `{"title":"Parcel from the depot"}`)
		if !replaced(id) || dealt(id) {
			t.Fatal("an edit that did not save the wait must leave the replaced park alone")
		}
		e.must("PATCH", "/api/v1/todos/"+id, sameWords)
		if replaced(id) || !dealt(id) {
			t.Fatal("the wait saved through PATCH still reads as the replaced one")
		}
		kept(id)

		// The wait taken off first, on a to-do of its own: nothing is marked until the same words are saved again.
		id = replacedWait("Letter")
		if !replaced(id) {
			t.Fatal("setup: the second wait should read as the one the later review replaced")
		}
		e.must("PATCH", "/api/v1/todos/"+id, `{"waiting_kind":""}`)
		if cur, _ := e.todo(id); cur.WaitingKind != "" || cur.WaitingOn != "" || dealt(id) {
			t.Fatalf("taking the wait off must clear it and leave the park unmarked: kind=%q on=%q dealt=%v", cur.WaitingKind, cur.WaitingOn, dealt(id))
		}
		e.must("PATCH", "/api/v1/todos/"+id, sameWords)
		if replaced(id) || !dealt(id) {
			t.Fatal("the wait saved again after it was taken off still reads as the replaced one")
		}
		kept(id)
	})
}
