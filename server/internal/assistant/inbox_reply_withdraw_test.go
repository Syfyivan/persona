//go:build !assistant_shard || assistant_inbox

package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/inboxreconcile"
	"github.com/nwverse/persona/server/internal/connector"
	"github.com/nwverse/persona/server/internal/proto"
)

// Withdrawing one pending Inbox reply draft from the main conversation (inbox_reply_withdraw.go; the decisions over
// facts are tested in inboxreconcile). No test here calls a model: drafts are handed in through the tools the processing
// conversation uses, the owner's words are the hub-vouched turn the fake hub holds.

const withdrawDraft = "可以，周四下班前把报价发给你，请查收"

// withdrawHub is handledHub with the main conversation m1 on the assistant's machine and version 1 of a reply draft
// waiting on the item.
func withdrawHub(t *testing.T) (*inboxHub, *extensionLark, *InboxItem) {
	t.Helper()
	h, lark, it := handledHub(t)
	setSettings(t, h.Service, func(v *Settings) { v.Main, v.MachineID = "m1", "server" })
	h.f.setSessions("server", proto.Session{SessionID: "s1", Status: proto.StatusWorking},
		proto.Session{SessionID: "m1", Assistant: true, Status: proto.StatusIdle})
	if _, err := suggestTool(t, h, string(rawJSON(map[string]string{"kind": "reply", "text": withdrawDraft}))); err != nil {
		t.Fatal(err)
	}
	return h, lark, it
}

// replyWithdrawArgs names the item as it stands now and version of its draft.
func replyWithdrawArgs(h *inboxHub, it *InboxItem, version int) json.RawMessage {
	h.Service.inbox.mu.Lock()
	defer h.Service.inbox.mu.Unlock()
	return rawJSON(map[string]any{"item_id": it.ID, "version": inboxVersion(it), "suggestion_version": version})
}

func withdrawTool(h *inboxHub, machine, session string, args json.RawMessage) (string, error) {
	return h.Service.runTool(context.Background(), machine, session, inboxReplyWithdrawTool, args)
}

// ownerSays makes the main conversation's turn under way the owner's own message with these words.
func ownerSays(t *testing.T, h *inboxHub, words string) {
	t.Helper()
	seedVerifiedOwnerTurn(t, h.Service, h.f, "server", "m1", words)
}

// withdrawState is what a withdrawal must change or leave, read under the item's lock.
type withdrawState struct {
	version   int // the current suggestion's, 0 for none
	text      string
	mirror    string // the copy old apps read
	drafted   bool
	open      bool
	withdrawn int // chain entries
	records   int
	chain     int
}

func withdrawStateOf(h *inboxHub, it *InboxItem) withdrawState {
	h.Service.inbox.mu.Lock()
	defer h.Service.inbox.mu.Unlock()
	out := withdrawState{open: it.open(), records: len(it.WithdrawnReplies), chain: len(it.Chain)}
	if g := currentSuggestion(it); g != nil {
		out.version, out.text = g.Version, g.Text
	}
	if it.Agent != nil {
		out.mirror, out.drafted = it.Agent.Draft, it.Agent.State == AgentDrafted
	}
	for _, e := range it.Chain {
		if e.Kind == ChainWithdrawn {
			out.withdrawn++
		}
	}
	return out
}

// untouched fails unless the draft stands exactly as withdrawHub left it.
func untouched(t *testing.T, h *inboxHub, it *InboxItem, lark *extensionLark, what string) {
	t.Helper()
	if st := withdrawStateOf(h, it); st.version != 1 || st.text != withdrawDraft || st.mirror != withdrawDraft || !st.drafted ||
		!st.open || st.withdrawn != 0 || st.records != 0 {
		t.Fatalf("%s changed the draft: %+v", what, st)
	}
	if len(lark.got) != 0 {
		t.Fatalf("%s sent something: %+v", what, lark.got)
	}
}

func storedInboxRow(t *testing.T, h *inboxHub, id string) InboxItem {
	t.Helper()
	h.st.imu.Lock()
	raw := slices.Clone(h.st.rows[id])
	h.st.imu.Unlock()
	var it InboxItem
	if err := json.Unmarshal(raw, &it); err != nil {
		t.Fatalf("stored row of %s: %v", id, err)
	}
	return it
}

// The owner tells the main conversation to withdraw the draft for 张三: it is withdrawn at once, with no card. Only the
// draft goes: the item stays open with its messages, tier, summary, processing conversation and chain, the chain says
// who withdrew it, the stored row agrees, and every way an app could still send the old words is refused.
func TestInboxReplyWithdrawOnTheOwnersWords(t *testing.T) {
	h, lark, it := withdrawHub(t)
	h.Service.inbox.mu.Lock()
	chainBefore, tier, count, summary, last := len(it.Chain), it.Tier, it.Count, it.Summary, it.Last
	h.Service.inbox.mu.Unlock()
	ownerSays(t, h, "把给张三的那条回复草稿撤回")

	out, err := withdrawTool(h, "server", "m1", replyWithdrawArgs(h, it, 1))
	if err != nil || !strings.Contains(out, "Withdrew reply draft version 1") {
		t.Fatalf("withdraw: %q, %v", out, err)
	}
	if qs := h.Service.pendingQuestions(); len(qs) != 0 {
		t.Fatalf("the owner's own instruction was asked again: %+v", qs)
	}
	if st := withdrawStateOf(h, it); st.version != 0 || st.mirror != "" || st.drafted || !st.open || st.withdrawn != 1 || st.records != 1 ||
		st.chain != chainBefore+1 {
		t.Fatalf("after the withdrawal: %+v (chain was %d)", st, chainBefore)
	}
	h.Service.inbox.mu.Lock()
	entry, listed := it.Chain[len(it.Chain)-1], it.listed()
	kept := it.Tier == tier && it.Count == count && it.Summary == summary && it.Last == last && it.DoneAt == nil &&
		it.Agent != nil && it.Agent.SessionID == "s1"
	h.Service.inbox.mu.Unlock()
	if !kept {
		t.Fatal("the withdrawal changed the item's messages, tier, summary or processing conversation")
	}
	if entry.Kind != ChainWithdrawn || entry.Via != ViaUser || entry.Link == nil || entry.Link.SessionID != "m1" || entry.Link.MachineID != "server" ||
		!strings.Contains(entry.Detail, withdrawDraft) {
		t.Fatalf("chain entry: %+v", entry)
	}
	if listed.Suggestion != nil || listed.WithdrawnReplies != nil || listed.Agent == nil || listed.Agent.Draft != "" {
		t.Fatalf("the list still offers the draft: %+v / %+v", listed.Suggestion, listed.Agent)
	}
	if row := storedInboxRow(t, h, it.ID); row.Suggestion != nil || row.Agent == nil || row.Agent.Draft != "" || len(row.WithdrawnReplies) != 1 ||
		row.WithdrawnReplies[0].Version != 1 || row.WithdrawnReplies[0].Text != withdrawDraft || row.DoneAt != nil {
		t.Fatalf("stored row: %+v / %+v / %+v", row.Suggestion, row.Agent, row.WithdrawnReplies)
	}

	// The buttons an app may still show: "Send" on the versioned draft, and an old app's send of the copy it read.
	if code, res := suggestionCall(t, h, it.ID, `{"version":1,"action":"confirm"}`); code != http.StatusConflict || res["code"] != "suggestion_stale" {
		t.Fatalf("confirming the withdrawn version: %d %v", code, res)
	}
	body := string(rawJSON(map[string]string{"text": withdrawDraft}))
	if code, res := inboxCall(t, h.routes(), "POST", "/api/v1/inbox/"+it.ID+"/reply", body); code != http.StatusConflict ||
		res["code"] != replyDraftWithdrawnCode || res["delivered"] != "none" {
		t.Fatalf("an old app's send of the withdrawn words: %d %v", code, res)
	}
	if len(lark.got) != 0 {
		t.Fatalf("a withdrawn draft went out: %+v", lark.got)
	}
	// The owner's own different words are a reply like any other.
	if code, res := inboxCall(t, h.routes(), "POST", "/api/v1/inbox/"+it.ID+"/reply", `{"text":"我晚点自己回你"}`); code != http.StatusOK {
		t.Fatalf("the owner's own reply: %d %v", code, res)
	}
	if len(lark.got) != 1 || lark.got[0].Text != "我晚点自己回你" {
		t.Fatalf("sent: %+v", lark.got)
	}
}

// Nobody but the main conversation withdraws, whatever the owner's turn says: not the processing conversation, not
// another conversation, not the main conversation's id on another machine, not a side chat speaking for it, not a
// reader of outside content.
func TestInboxReplyWithdrawRefusesEveryOtherCaller(t *testing.T) {
	h, lark, it := withdrawHub(t)
	ownerSays(t, h, "把给张三的那条回复草稿撤回")
	args := replyWithdrawArgs(h, it, 1)
	for _, c := range []struct{ name, machine, session string }{
		{"the processing conversation", "server", "s1"},
		{"another conversation", "server", "x9"},
		{"the main conversation's id on another machine", "box", "m1"},
		{"no conversation", "server", ""},
		{"no machine", "", "m1"},
	} {
		if _, err := withdrawTool(h, c.machine, c.session, args); err == nil || !strings.Contains(err.Error(), "only available in Persona's main conversation") {
			t.Fatalf("%s: %v", c.name, err)
		}
		untouched(t, h, it, lark, c.name)
	}
	side := context.WithValue(context.Background(), asideCallerKey{}, asideCallerRef{session: "side1", source: "m1"})
	if _, err := h.Service.toolInboxReplyWithdraw(side, "server", "m1", args); !errors.Is(err, inboxreconcile.ErrReplyWithdrawCaller) {
		t.Fatalf("a side chat: %v", err)
	}
	if _, err := h.Service.toolInboxReplyWithdraw(withOutwardReader(context.Background()), "server", "m1", args); !errors.Is(err, inboxreconcile.ErrReplyWithdrawCaller) {
		t.Fatalf("a reader of outside content: %v", err)
	}
	untouched(t, h, it, lark, "a refused caller")
	if qs := h.Service.pendingQuestions(); len(qs) != 0 {
		t.Fatalf("a refused caller reached the owner: %+v", qs)
	}
}

// The call names the item as it was read and one draft version. Anything else stands: an item that moved on, a draft
// replaced meanwhile, a suggestion that is not a reply draft, a reply being sent, in doubt or sent, a filed item.
func TestInboxReplyWithdrawRefusesWhatItWasNotAskedAbout(t *testing.T) {
	sayAndCall := func(t *testing.T, h *inboxHub, args json.RawMessage) error {
		t.Helper()
		ownerSays(t, h, "把给张三的那条回复草稿撤回")
		_, err := withdrawTool(h, "server", "m1", args)
		return err
	}
	t.Run("arguments", func(t *testing.T) {
		h, lark, it := withdrawHub(t)
		for _, args := range []string{`{}`, `{"item_id":"lark:f1:100","version":"x"}`, `{"item_id":"lark:f1:100","suggestion_version":1}`,
			`{"version":"x","suggestion_version":1}`, `{"item_id":"lark:f1:100","version":"x","suggestion_version":0}`} {
			if err := sayAndCall(t, h, json.RawMessage(args)); err == nil || !strings.Contains(err.Error(), "are required") {
				t.Fatalf("%s: %v", args, err)
			}
		}
		if err := sayAndCall(t, h, rawJSON(map[string]any{"item_id": "lark:f9:1", "version": "x", "suggestion_version": 1})); !errors.Is(err, errNoInboxItem) {
			t.Fatalf("an unknown item: %v", err)
		}
		untouched(t, h, it, lark, "a malformed call")
	})
	t.Run("another item version", func(t *testing.T) {
		h, lark, it := withdrawHub(t)
		if err := sayAndCall(t, h, rawJSON(map[string]any{"item_id": it.ID, "version": "0000000000000000", "suggestion_version": 1})); !errors.Is(err, inboxreconcile.ErrReplyWithdrawMoved) {
			t.Fatalf("a made-up item version: %v", err)
		}
		// Read, then 张三 writes again before the call arrives.
		read := replyWithdrawArgs(h, it, 1)
		h.Service.inbox.mu.Lock()
		it.Last, it.Count = "101", 2
		h.Service.inbox.mu.Unlock()
		if err := sayAndCall(t, h, read); !errors.Is(err, inboxreconcile.ErrReplyWithdrawMoved) {
			t.Fatalf("an item that moved on: %v", err)
		}
		h.Service.inbox.mu.Lock()
		it.Last, it.Count = "100", 1
		h.Service.inbox.mu.Unlock()
		untouched(t, h, it, lark, "a stale item version")
	})
	t.Run("another draft version", func(t *testing.T) {
		h, lark, it := withdrawHub(t)
		if err := sayAndCall(t, h, replyWithdrawArgs(h, it, 2)); !errors.Is(err, inboxreconcile.ErrReplyWithdrawStale) {
			t.Fatalf("a version that does not exist: %v", err)
		}
		untouched(t, h, it, lark, "a wrong draft version")
		// The processing conversation rewrites the draft; the call still names version 1.
		const rewritten = "可以，周五上午把报价发给你"
		if _, err := suggestTool(t, h, string(rawJSON(map[string]string{"kind": "reply", "text": rewritten}))); err != nil {
			t.Fatal(err)
		}
		if err := sayAndCall(t, h, replyWithdrawArgs(h, it, 1)); !errors.Is(err, inboxreconcile.ErrReplyWithdrawStale) {
			t.Fatalf("a replaced version: %v", err)
		}
		if st := withdrawStateOf(h, it); st.version != 2 || st.text != rewritten || st.mirror != rewritten || st.withdrawn != 0 || st.records != 0 {
			t.Fatalf("the newer draft was touched: %+v", st)
		}
	})
	t.Run("not a reply draft", func(t *testing.T) {
		for _, change := range []func(*InboxSuggestion){
			func(g *InboxSuggestion) { g.Kind = SuggestTodo },
			func(g *InboxSuggestion) { g.Handback = true },
		} {
			h, lark, it := withdrawHub(t)
			h.Service.inbox.mu.Lock()
			change(it.Suggestion)
			h.Service.inbox.mu.Unlock()
			if err := sayAndCall(t, h, replyWithdrawArgs(h, it, 1)); !errors.Is(err, inboxreconcile.ErrReplyWithdrawKind) {
				t.Fatalf("not a reply draft: %v", err)
			}
			if st := withdrawStateOf(h, it); st.version != 1 || st.withdrawn != 0 || st.records != 0 || len(lark.got) != 0 {
				t.Fatalf("a suggestion that is not a reply draft was touched: %+v", st)
			}
		}
	})
	t.Run("a reply on its way", func(t *testing.T) {
		for _, c := range []struct {
			name   string
			status string
			active bool
			want   error
		}{
			{"sending", suggestionSending, true, inboxreconcile.ErrReplyWithdrawBusy},
			{"sending, its sender gone", suggestionSending, false, inboxreconcile.ErrReplyWithdrawBusy},
			{"in doubt", suggestionUnknown, false, inboxreconcile.ErrReplyWithdrawBusy},
			{"failed, being retried", suggestionFailed, true, inboxreconcile.ErrReplyWithdrawBusy},
			{"sent", suggestionSent, false, inboxreconcile.ErrReplyWithdrawSent},
		} {
			h, lark, it := withdrawHub(t)
			h.Service.inbox.mu.Lock()
			it.SuggestionAttempts = append(it.SuggestionAttempts, &InboxSuggestionAttempt{Version: 1, Status: c.status, Text: withdrawDraft,
				At: time.Now().UTC(), active: c.active})
			h.Service.inbox.mu.Unlock()
			if err := sayAndCall(t, h, replyWithdrawArgs(h, it, 1)); !errors.Is(err, c.want) {
				t.Fatalf("%s: %v", c.name, err)
			}
			if st := withdrawStateOf(h, it); st.version != 1 || st.text != withdrawDraft || st.withdrawn != 0 || st.records != 0 || len(lark.got) != 0 {
				t.Fatalf("%s: the draft was touched: %+v", c.name, st)
			}
		}
	})
	t.Run("a draft still being saved", func(t *testing.T) {
		h, lark, it := withdrawHub(t)
		h.Service.inbox.mu.Lock()
		it.Suggestion.ReplyPublicationPending = true
		h.Service.inbox.mu.Unlock()
		if err := sayAndCall(t, h, replyWithdrawArgs(h, it, 1)); !errors.Is(err, inboxreconcile.ErrReplyWithdrawSave) {
			t.Fatalf("a draft still being saved: %v", err)
		}
		if st := withdrawStateOf(h, it); st.version != 1 || st.withdrawn != 0 || st.records != 0 || len(lark.got) != 0 {
			t.Fatalf("the draft was touched: %+v", st)
		}
	})
	t.Run("a filed item", func(t *testing.T) {
		h, lark, it := withdrawHub(t)
		args := replyWithdrawArgs(h, it, 1)
		now := time.Now().UTC()
		h.Service.inbox.mu.Lock()
		it.DoneAt, it.DoneBy = &now, "user"
		h.Service.inbox.mu.Unlock()
		if err := sayAndCall(t, h, args); !errors.Is(err, inboxreconcile.ErrReplyWithdrawFiled) {
			t.Fatalf("a filed item: %v", err)
		}
		if st := withdrawStateOf(h, it); st.withdrawn != 0 || st.records != 0 || len(lark.got) != 0 {
			t.Fatalf("a filed item was touched: %+v", st)
		}
	})
}

// A failed send that nothing is retrying has a known outcome (nothing went out): its draft can be withdrawn.
func TestInboxReplyWithdrawAfterAKnownFailedSend(t *testing.T) {
	h, lark, it := withdrawHub(t)
	h.Service.inbox.mu.Lock()
	it.SuggestionAttempts = append(it.SuggestionAttempts, &InboxSuggestionAttempt{Version: 1, Status: suggestionFailed, Retryable: true,
		Text: withdrawDraft, At: time.Now().UTC()})
	h.Service.inbox.mu.Unlock()
	ownerSays(t, h, "张三那条别发了，撤掉")
	if out, err := withdrawTool(h, "server", "m1", replyWithdrawArgs(h, it, 1)); err != nil || !strings.Contains(out, "Withdrew reply draft version 1") {
		t.Fatalf("withdraw: %q, %v", out, err)
	}
	if st := withdrawStateOf(h, it); st.version != 0 || st.withdrawn != 1 || len(lark.got) != 0 {
		t.Fatalf("after the withdrawal: %+v, sent %d", st, len(lark.got))
	}
	if code, res := suggestionCall(t, h, it.ID, `{"version":1,"action":"confirm"}`); code != http.StatusConflict || len(lark.got) != 0 {
		t.Fatalf("retrying the withdrawn version: %d %v, sent %d", code, res, len(lark.got))
	}
}

// answerWithdrawCard answers the confirmation card the tool opened and returns what the tool then said.
func answerWithdrawCard(t *testing.T, h *inboxHub, args json.RawMessage, allow bool, before func(proto.Interaction)) (string, error, error) {
	t.Helper()
	type result struct {
		out string
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, err := withdrawTool(h, "server", "m1", args)
		done <- result{out, err}
	}()
	card, ok := awaitCard(h.Service)
	if !ok {
		t.Fatal("no confirmation card")
	}
	if before != nil {
		before(card)
	}
	_, answerErr := h.Service.Action(context.Background(), Action{Op: "answer", InteractionID: card.ID,
		Answer: rawJSON(proto.Resolution{Allow: &allow})})
	select {
	case r := <-done:
		return r.out, r.err, answerErr
	case <-time.After(5 * time.Second):
		t.Fatal("the tool did not return after the card was answered")
		return "", nil, nil
	}
}

// When the server cannot tell from the owner's own words that they asked for this draft back, the owner says so on a
// card that shows the item and the draft; nothing changes until they approve, and nothing if they decline. The model
// calling the tool is never enough: a turn nobody vouched for, the owner talking about something else, an instruction
// that names no item, one that names another item, and words too long to be only an instruction all go to the card.
// So does everything that is not a plain instruction about this one draft: told not to, one withdrawn and one kept,
// what somebody else asked for, a question.
func TestInboxReplyWithdrawAsksTheOwnerWhenTheirWordsDoNotSayIt(t *testing.T) {
	for _, c := range []struct {
		name  string
		words string // "" for a turn nobody vouched for
		allow bool
	}{
		{"a turn that is not the owner's", "", true},
		{"the owner talks about something else", "今天收件箱里有什么要我处理的", true},
		{"an instruction that names no item", "把那条草稿撤回", true},
		{"an instruction about another item", "把给李四的回复草稿撤回", true},
		{"words long enough to carry pasted text", "把给张三的回复草稿撤回。" + strings.Repeat("转发的内容。", 80), true},
		{"the owner says not to withdraw it", "不要撤回张三的草稿", false},
		{"one withdrawn and one kept", "撤回张三的，保留李四的", true},
		{"what somebody else asked for", "李四让我把张三那条撤回", true},
		{"a question", "张三那条要不要撤回", false},
		{"the owner declines", "把那条草稿撤回", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, lark, it := withdrawHub(t)
			if c.words != "" {
				ownerSays(t, h, c.words)
			}
			out, err, answerErr := answerWithdrawCard(t, h, replyWithdrawArgs(h, it, 1), c.allow, func(card proto.Interaction) {
				if card.ToolName != inboxReplyWithdrawTool || card.Kind != proto.IxPermission || card.SessionID != "m1" || card.MachineID != "server" ||
					!strings.Contains(card.Summary, "张三") || !strings.Contains(card.Summary, withdrawDraft) {
					t.Errorf("card: %+v", card)
				}
				untouched(t, h, it, lark, "a card nobody answered yet")
			})
			if answerErr != nil {
				t.Fatalf("answer: %v", answerErr)
			}
			if !c.allow {
				if err != nil || !strings.Contains(out, "declined") {
					t.Fatalf("declined: %q, %v", out, err)
				}
				untouched(t, h, it, lark, "a declined card")
				return
			}
			if err != nil || !strings.Contains(out, "Withdrew reply draft version 1") {
				t.Fatalf("approved: %q, %v", out, err)
			}
			if st := withdrawStateOf(h, it); st.version != 0 || st.mirror != "" || st.withdrawn != 1 || st.records != 1 || !st.open || len(lark.got) != 0 {
				t.Fatalf("after the approval: %+v, sent %d", st, len(lark.got))
			}
		})
	}
}

// A card names one item version and one draft version. Approved after the draft was rewritten, or after new messages
// came, it withdraws nothing.
func TestInboxReplyWithdrawCardApprovedAfterTheDraftChanged(t *testing.T) {
	t.Run("the draft was rewritten", func(t *testing.T) {
		h, lark, it := withdrawHub(t)
		const rewritten = "可以，周五上午把报价发给你"
		_, _, answerErr := answerWithdrawCard(t, h, replyWithdrawArgs(h, it, 1), true, func(proto.Interaction) {
			if _, err := suggestTool(t, h, string(rawJSON(map[string]string{"kind": "reply", "text": rewritten}))); err != nil {
				t.Error(err)
			}
		})
		if !answerEnded(answerErr, "approval_stale") {
			t.Fatalf("answer: %v", answerErr)
		}
		if st := withdrawStateOf(h, it); st.version != 2 || st.text != rewritten || st.mirror != rewritten || st.withdrawn != 0 || st.records != 0 || len(lark.got) != 0 {
			t.Fatalf("the rewritten draft was touched: %+v, sent %d", st, len(lark.got))
		}
	})
	t.Run("new messages came", func(t *testing.T) {
		h, lark, it := withdrawHub(t)
		_, _, answerErr := answerWithdrawCard(t, h, replyWithdrawArgs(h, it, 1), true, func(proto.Interaction) {
			h.Service.inbox.mu.Lock()
			it.Last, it.Count = "101", 2
			h.Service.inbox.mu.Unlock()
		})
		if !answerEnded(answerErr, "approval_stale") {
			t.Fatalf("answer: %v", answerErr)
		}
		if st := withdrawStateOf(h, it); st.version != 1 || st.text != withdrawDraft || st.withdrawn != 0 || st.records != 0 || len(lark.got) != 0 {
			t.Fatalf("the draft of an item that moved on was touched: %+v, sent %d", st, len(lark.got))
		}
	})
}

// Asked twice (a retried call, or the model calling again), the second answers that it was already withdrawn and
// changes nothing: one chain entry, one record, no card.
func TestInboxReplyWithdrawRepeated(t *testing.T) {
	h, lark, it := withdrawHub(t)
	ownerSays(t, h, "把给张三的那条回复草稿撤回")
	args := replyWithdrawArgs(h, it, 1)
	if _, err := withdrawTool(h, "server", "m1", args); err != nil {
		t.Fatal(err)
	}
	first := withdrawStateOf(h, it)
	for range 2 {
		out, err := withdrawTool(h, "server", "m1", args)
		if err != nil || !strings.Contains(out, "already withdrawn") {
			t.Fatalf("again: %q, %v", out, err)
		}
	}
	// The same from a turn that is not the owner's: still only the answer, no card.
	h.f.mu.Lock()
	delete(h.f.sentItems, "m1")
	h.f.mu.Unlock()
	if out, err := withdrawTool(h, "server", "m1", args); err != nil || !strings.Contains(out, "already withdrawn") {
		t.Fatalf("again, unvouched: %q, %v", out, err)
	}
	r, err := h.Service.withdrawInboxReply(context.Background(), it.ID, "whatever it was", 1, SessionRef{MachineID: "server", SessionID: "m1"})
	if err != nil || !r.already {
		t.Fatalf("the withdrawal itself, again: %+v, %v", r, err)
	}
	if st := withdrawStateOf(h, it); st != first || st.withdrawn != 1 || st.records != 1 || len(lark.got) != 0 {
		t.Fatalf("a repeat changed the item: %+v, was %+v", st, first)
	}
	if qs := h.Service.pendingQuestions(); len(qs) != 0 {
		t.Fatalf("a repeat reached the owner: %+v", qs)
	}
}

// The withdrawal that could not be saved did not happen: the call fails, the draft and its copy for old apps are back
// as they were, the chain has no withdrawal, and once the database answers again the same call withdraws it.
func TestInboxReplyWithdrawNotSaved(t *testing.T) {
	h, lark, it := withdrawHub(t)
	ownerSays(t, h, "把给张三的那条回复草稿撤回")
	args := replyWithdrawArgs(h, it, 1)
	inboxWriteFails(h.st, true)
	if out, err := withdrawTool(h, "server", "m1", args); !errors.Is(err, errInboxNotPersisted) {
		t.Fatalf("with the database down: %q, %v", out, err)
	}
	untouched(t, h, it, lark, "a withdrawal that was not saved")
	if row := storedInboxRow(t, h, it.ID); row.Suggestion == nil || row.Suggestion.Version != 1 || len(row.WithdrawnReplies) != 0 {
		t.Fatalf("stored row after the failure: %+v / %+v", row.Suggestion, row.WithdrawnReplies)
	}
	// Nothing was withdrawn, so the draft still sends nothing by itself and the old words are not fenced.
	h.Service.inbox.mu.Lock()
	refused := h.Service.inbox.items[it.ID] != nil && len(it.WithdrawnReplies) != 0
	h.Service.inbox.mu.Unlock()
	if refused {
		t.Fatal("a withdrawal that was not saved left its record")
	}
	inboxWriteFails(h.st, false)
	if out, err := withdrawTool(h, "server", "m1", args); err != nil || !strings.Contains(out, "Withdrew reply draft version 1") {
		t.Fatalf("with the database back: %q, %v", out, err)
	}
	if st := withdrawStateOf(h, it); st.version != 0 || st.withdrawn != 1 || st.records != 1 || len(lark.got) != 0 {
		t.Fatalf("after the retry: %+v, sent %d", st, len(lark.got))
	}
}

// raceLark makes the hub's Feishu connector run during once, inside its next send.
func raceLark(h *inboxHub, lark *extensionLark, during func()) {
	h.in.mu.Lock()
	defer h.in.mu.Unlock()
	for i, c := range h.in.conns {
		if c == connector.Connector(lark) {
			h.in.conns[i] = &extensionLarkRacing{extensionLark: lark, during: during}
		}
	}
}

// A withdrawal that arrives while the draft is being sent finds the send under way and changes nothing; it does not
// get in after the send either. The reply goes out once and the chain has no withdrawal.
func TestInboxReplyWithdrawDuringASend(t *testing.T) {
	h, lark, it := withdrawHub(t)
	by := SessionRef{MachineID: "server", SessionID: "m1"}
	h.Service.inbox.mu.Lock()
	version := inboxVersion(it)
	h.Service.inbox.mu.Unlock()
	var during error
	late := make(chan error, 1)
	raceLark(h, lark, func() {
		h.Service.inbox.mu.Lock()
		during = replyWithdrawGuard(it, version, 1)
		h.Service.inbox.mu.Unlock()
		go func() { // waits for the send, as a real call would
			_, err := h.Service.withdrawInboxReply(context.Background(), it.ID, version, 1, by)
			late <- err
		}()
	})
	if code, res := suggestionCall(t, h, it.ID, `{"version":1,"action":"confirm"}`); code != http.StatusOK {
		t.Fatalf("confirm: %d %v", code, res)
	}
	if !errors.Is(during, inboxreconcile.ErrReplyWithdrawBusy) {
		t.Fatalf("the guard during the send: %v", during)
	}
	select {
	case err := <-late:
		if err == nil {
			t.Fatal("a withdrawal succeeded for a reply that went out")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the withdrawal never returned")
	}
	if st := withdrawStateOf(h, it); st.withdrawn != 0 || st.records != 0 || len(lark.got) != 1 || lark.got[0].Text != withdrawDraft {
		t.Fatalf("after the send: %+v, sent %+v", st, lark.got)
	}
}

// "Send" and a withdrawal of the same draft at the same moment: exactly one of them happens, whichever way it falls.
func TestInboxReplyWithdrawAndSendNeverBothSucceed(t *testing.T) {
	for i := range 12 {
		h, lark, it := withdrawHub(t)
		h.Service.inbox.mu.Lock()
		version := inboxVersion(it)
		h.Service.inbox.mu.Unlock()
		var wg sync.WaitGroup
		var code int
		var withdrawErr error
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			code, _ = suggestionCall(t, h, it.ID, `{"version":1,"action":"confirm"}`)
		}()
		go func() {
			defer wg.Done()
			<-start
			_, withdrawErr = h.Service.withdrawInboxReply(context.Background(), it.ID, version, 1, SessionRef{MachineID: "server", SessionID: "m1"})
		}()
		close(start)
		wg.Wait()
		st := withdrawStateOf(h, it)
		sent, withdrawn := len(lark.got) == 1, st.withdrawn == 1
		if sent == withdrawn || sent != (code == http.StatusOK) || withdrawn != (withdrawErr == nil) || len(lark.got) > 1 || st.withdrawn > 1 {
			t.Fatalf("round %d: sent %v (confirm %d, %d replies), withdrawn %v (%v): %+v", i, sent, code, len(lark.got), withdrawn, withdrawErr, st)
		}
		if st.version != 0 {
			t.Fatalf("round %d: the draft still stands after one of them won: %+v", i, st)
		}
	}
}

// After a withdrawal the processing conversation does not hand in another reply draft for the same messages by
// itself. New messages are another matter: it drafts for them as usual, under a version that was never used.
func TestInboxReplyWithdrawnIsNotDraftedAgainUnasked(t *testing.T) {
	h, lark, it := withdrawHub(t)
	ownerSays(t, h, "把给张三的那条回复草稿撤回")
	if _, err := withdrawTool(h, "server", "m1", replyWithdrawArgs(h, it, 1)); err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{withdrawDraft, "换个说法：周四给你报价"} {
		if _, err := suggestTool(t, h, string(rawJSON(map[string]string{"kind": "reply", "text": text}))); !errors.Is(err, errReplyRedraftWithdrawn) {
			t.Fatalf("a new draft for the same messages (%q): %v", text, err)
		}
	}
	if st := withdrawStateOf(h, it); st.version != 0 || st.mirror != "" || st.withdrawn != 1 {
		t.Fatalf("a refused draft changed the item: %+v", st)
	}
	// 张三 writes again: the next draft is for a new position.
	h.Service.inbox.mu.Lock()
	it.Last, it.Count = "101", 2
	h.Service.inbox.mu.Unlock()
	const next = "收到新的要求了，周五上午给你"
	if _, err := suggestTool(t, h, string(rawJSON(map[string]string{"kind": "reply", "text": next}))); err != nil {
		t.Fatalf("a draft for new messages: %v", err)
	}
	if st := withdrawStateOf(h, it); st.version != 2 || st.text != next || st.mirror != next || !st.drafted {
		t.Fatalf("the draft for new messages: %+v", st)
	}
	// The withdrawn version's button is still dead; the new one sends.
	if code, _ := suggestionCall(t, h, it.ID, `{"version":1,"action":"confirm"}`); code != http.StatusConflict || len(lark.got) != 0 {
		t.Fatalf("the withdrawn version after a new draft: %d, sent %d", code, len(lark.got))
	}
	if code, res := suggestionCall(t, h, it.ID, `{"version":2,"action":"confirm"}`); code != http.StatusOK || len(lark.got) != 1 || lark.got[0].Text != next {
		t.Fatalf("the new draft: %d %v, sent %+v", code, res, lark.got)
	}
}

// What lifts the fence against a new draft, and what does not (withdrawnReplyRedraftRefused).
func TestWithdrawnReplyRedraftRefused(t *testing.T) {
	at := time.Now().UTC()
	item := func() *InboxItem {
		it := &InboxItem{ID: "lark:f1:100", Source: "lark", Kind: KindDM, Account: "feishu", Last: "100",
			Lark: &InboxLark{AccountID: 1, FeedID: "f1", StartPosition: "100"}}
		it.WithdrawnReplies = []inboxWithdrawnReply{{Version: 1, Text: withdrawDraft, SourceOf: suggestionReplyTarget(it), At: at}}
		return it
	}
	handed := &SessionRef{MachineID: "server", SessionID: "m1"}
	for _, c := range []struct {
		name     string
		change   func(*InboxItem)
		kind     string
		handback bool
		from     *SessionRef
		refused  bool
	}{
		{name: "the processing conversation's own new reply", kind: SuggestReply, refused: true},
		{name: "nothing was withdrawn", kind: SuggestReply, change: func(it *InboxItem) { it.WithdrawnReplies = nil }},
		{name: "a to-do, not a reply", kind: SuggestTodo},
		{name: "a hand-back", kind: SuggestReply, handback: true},
		{name: "a conversation the owner handed the item to", kind: SuggestReply, from: handed},
		{name: "new messages", kind: SuggestReply, change: func(it *InboxItem) { it.Last = "101" }},
		{name: "an instruction waiting", kind: SuggestReply, change: func(it *InboxItem) {
			it.ReplyInstruction = &InboxChainEntry{Kind: ChainInstructed, At: at.Add(time.Second)}
		}},
		{name: "the owner asked again afterwards", kind: SuggestReply, change: func(it *InboxItem) {
			it.Chain = append(it.Chain, InboxChainEntry{Kind: ChainInstructed, At: at.Add(time.Second)})
		}},
		{name: "an instruction from before the withdrawal", kind: SuggestReply, refused: true, change: func(it *InboxItem) {
			it.Chain = append(it.Chain, InboxChainEntry{Kind: ChainInstructed, At: at.Add(-time.Second)})
		}},
	} {
		it := item()
		if c.change != nil {
			c.change(it)
		}
		err := withdrawnReplyRedraftRefused(it, c.kind, c.handback, c.from)
		if c.refused != errors.Is(err, errReplyRedraftWithdrawn) || !c.refused && err != nil {
			t.Errorf("%s: %v, want refused %v", c.name, err, c.refused)
		}
	}
}

// Which sends a withdrawal refuses afterwards, and which it leaves alone (withdrawnReplySendRefused).
func TestWithdrawnReplySendRefused(t *testing.T) {
	h, _, it := withdrawHub(t)
	ctx := context.Background()
	if err := h.Service.withdrawnReplySendRefused(ctx, it.ID, withdrawDraft, false, true); err != nil {
		t.Fatalf("before any withdrawal: %v", err)
	}
	h.Service.inbox.mu.Lock()
	version := inboxVersion(it)
	h.Service.inbox.mu.Unlock()
	if _, err := h.Service.withdrawInboxReply(ctx, it.ID, version, 1, SessionRef{MachineID: "server", SessionID: "m1"}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name             string
		text             string
		fromCard, direct bool
		refused          bool
		change           func()
	}{
		{name: "the withdrawn words as a direct reply", text: withdrawDraft, direct: true, refused: true},
		{name: "the withdrawn words with spaces around", text: "  " + withdrawDraft + "\n", direct: true, refused: true},
		{name: "a card of the item, any words", text: "别的话", fromCard: true, refused: true},
		{name: "other words as a direct reply", text: "我晚点自己回你", direct: true},
		{name: "a send that is neither a card nor a direct reply", text: withdrawDraft},
		{name: "the withdrawn words after new messages, at once", text: withdrawDraft, direct: true, refused: true, change: func() { it.Last = "101" }},
		{name: "the withdrawn words after new messages, later", text: withdrawDraft, direct: true, change: func() {
			it.Last = "101"
			it.WithdrawnReplies[0].At = time.Now().Add(-inboxreconcile.WithdrawnReplySendFence - time.Minute)
		}},
		{name: "the same position, however much later", text: withdrawDraft, direct: true, refused: true, change: func() {
			it.Last = "100"
			it.WithdrawnReplies[0].At = time.Now().Add(-48 * time.Hour)
		}},
		{name: "a newer draft with the same words", text: withdrawDraft, direct: true, change: func() {
			it.Suggestion = &InboxSuggestion{Version: 2, Kind: SuggestReply, Text: withdrawDraft, At: time.Now().UTC()}
		}},
		{name: "a card while a newer draft stands", text: withdrawDraft, fromCard: true},
	} {
		if c.change != nil {
			h.Service.inbox.mu.Lock()
			c.change()
			h.Service.inbox.mu.Unlock()
		}
		err := h.Service.withdrawnReplySendRefused(ctx, it.ID, c.text, c.fromCard, c.direct)
		if c.refused != errors.Is(err, errReplyDraftWithdrawn) || !c.refused && err != nil {
			t.Errorf("%s: %v, want refused %v", c.name, err, c.refused)
		}
	}
}

// messageCards are the message cards about item id in conv1, as stored.
func messageCards(t *testing.T, h *inboxHub, id string) []FeedItem {
	t.Helper()
	items, err := h.Service.rawFeed(context.Background(), "conv1", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	var out []FeedItem
	for _, it := range items {
		if it.Kind == feedMessage && it.Ref == id {
			out = append(out, it)
		}
	}
	return out
}

func feedCardAction(t *testing.T, h *inboxHub, cardID, action string, body any) (int, map[string]any) {
	t.Helper()
	return inboxCall(t, h.Service, http.MethodPost, "/api/v1/assistant/feed/"+cardID+"/"+action, string(rawJSON(body)))
}

// The copies of a draft outside the item: the message cards in the task's conversation. Discarding a card on one
// device only hides that card; the item's draft and the copy old apps read still stand, which is how a draft stayed
// sendable on the phone after it was discarded on the computer. A withdrawal retires every unsent card of the item,
// the discarded one included: none keeps the words, none sends, and the discard can no longer be undone into a card
// that sends. The item and its task stay as they were.
func TestInboxReplyWithdrawRetiresEveryCopy(t *testing.T) {
	h, rc, it := cardHub(t)
	ctx := context.Background()
	const first, second = "The fix is in progress; I will report the verification result.", "The fix is merged; details are in the pull request."
	draft(t, h, first)
	draft(t, h, second)
	before := messageCards(t, h, it.ID)
	if len(before) == 0 {
		t.Fatal("no message card for the draft")
	}
	// The computer discards the first card.
	code, out := feedCardAction(t, h, before[0].ID, "dismiss", map[string]string{"draft": cardBody(t, before[0]).Draft})
	if code != http.StatusOK || out["dismissal_id"] == "" {
		t.Fatalf("dismiss: %d %v", code, out)
	}
	dismissal := out["dismissal_id"].(string)
	h.Service.inbox.mu.Lock()
	g := currentSuggestion(it)
	stands := g != nil && g.Text == second && it.Agent.Draft == second
	version, itemVersion := 0, inboxVersion(it)
	if g != nil {
		version = g.Version
	}
	h.Service.inbox.mu.Unlock()
	if !stands {
		t.Fatal("discarding a card should leave the item's draft standing: that is the state the withdrawal exists for")
	}
	task := onlyTodo(h.Service)

	r, err := h.Service.withdrawInboxReply(ctx, it.ID, itemVersion, version, SessionRef{MachineID: "box", SessionID: "conv1"})
	if err != nil || r.already || r.cards != len(before) {
		t.Fatalf("withdraw: %+v, %v (cards before: %d)", r, err, len(before))
	}
	if r.item.Suggestion != nil || r.item.Agent == nil || r.item.Agent.Draft != "" || r.item.DoneAt != nil {
		t.Fatalf("the item as listed after the withdrawal: %+v / %+v", r.item.Suggestion, r.item.Agent)
	}
	after := messageCards(t, h, it.ID)
	if len(after) != len(before) {
		t.Fatalf("cards: %d, were %d", len(after), len(before))
	}
	for i, card := range after {
		b := cardBody(t, card)
		if b.Draft != "" || cardWithdrawnAt(card) == nil || b.DismissalID == "" || cardSentAt(card) != nil {
			t.Fatalf("card %d was not retired: %+v", i, b)
		}
		// "Send" from a page that still shows the old card.
		for _, text := range []string{first, second} {
			body := string(rawJSON(map[string]string{"text": text, "card": card.ID}))
			if code, res := inboxCall(t, h.routes(), "POST", "/api/v1/inbox/"+it.ID+"/reply", body); code != http.StatusConflict ||
				res["code"] != replyDraftWithdrawnCode {
				t.Fatalf("Send on retired card %d: %d %v", i, code, res)
			}
		}
		if code, _ := feedCardAction(t, h, card.ID, "undo-dismiss", map[string]string{"dismissal_id": b.DismissalID}); code != http.StatusConflict {
			t.Fatalf("Undo on retired card %d: %d", i, code)
		}
	}
	if kept := cardBody(t, after[0]).DismissalID; kept != dismissal {
		t.Fatalf("the discarded card lost its decision: %q, was %q", kept, dismissal)
	}
	// An old app posts the copy it read, without a card.
	if code, res := inboxCall(t, h.routes(), "POST", "/api/v1/inbox/"+it.ID+"/reply", string(rawJSON(map[string]string{"text": second}))); code != http.StatusConflict ||
		res["code"] != replyDraftWithdrawnCode {
		t.Fatalf("an old app's send: %d %v", code, res)
	}
	// Retiring again finds nothing left to retire.
	if n := h.Service.retireWithdrawnReplyCards(ctx, it.ID, task.ID, time.Now().Add(-time.Hour), time.Now()); n != 0 {
		t.Fatalf("retired %d cards a second time", n)
	}
	if len(rc.got) != 0 {
		t.Fatalf("a withdrawn draft went out: %+v", rc.got)
	}
	h.Service.inbox.mu.Lock()
	open, agent := it.open(), it.Agent != nil && it.Agent.TodoID == task.ID
	h.Service.inbox.mu.Unlock()
	if now := onlyTodo(h.Service); !open || !agent || now.DoneAt != nil || len(now.Agents) != len(task.Agents) {
		t.Fatalf("the withdrawal changed the item or its task: open %v, linked %v, task %+v", open, agent, now)
	}
}

// Retiring is for the withdrawn draft's cards only. A card that copies the draft pending on the item now is that
// draft's, and a card put in after the withdrawal belongs to a draft made since: both keep their words and still send.
func TestInboxReplyWithdrawLeavesANewerDraftsCards(t *testing.T) {
	h, _, it := cardHub(t)
	ctx := context.Background()
	const words = "The fix is merged; details are in the pull request."
	draft(t, h, words)
	before := messageCards(t, h, it.ID)
	if len(before) == 0 {
		t.Fatal("no message card for the draft")
	}
	task := onlyTodo(h.Service)
	kept := func(what string) {
		t.Helper()
		after := messageCards(t, h, it.ID)
		if len(after) != len(before) {
			t.Fatalf("%s: cards: %d, were %d", what, len(after), len(before))
		}
		for i, card := range after {
			if b := cardBody(t, card); b.Draft != words || cardWithdrawnAt(card) != nil || b.DismissalID != "" {
				t.Fatalf("%s: card %d was retired: %+v", what, i, b)
			}
		}
	}

	// The same words are the draft pending on the item: its cards are not a withdrawn draft's.
	if n := h.Service.retireWithdrawnReplyCards(ctx, it.ID, task.ID, time.Now().Add(-time.Hour), time.Now()); n != 0 {
		t.Fatalf("retired %d cards of the draft that stands", n)
	}
	kept("the standing draft")

	// No draft stands, and the withdrawal being cleaned up after happened before these cards were put in.
	h.Service.inbox.mu.Lock()
	standing, mirror := it.Suggestion, it.Agent.Draft
	it.Suggestion, it.Agent.Draft = nil, ""
	gone := pendingReplyDraft(it) == nil
	h.Service.inbox.mu.Unlock()
	if !gone {
		t.Fatal("the item still holds a pending reply draft")
	}
	if n := h.Service.retireWithdrawnReplyCards(ctx, it.ID, task.ID, time.Now().Add(-2*time.Hour), time.Now().Add(-time.Hour)); n != 0 {
		t.Fatalf("retired %d cards put in after the withdrawal", n)
	}
	kept("an earlier withdrawal")

	// The same cards at the time of a withdrawal that covers them are retired: the two checks above held them, nothing else.
	if n := h.Service.retireWithdrawnReplyCards(ctx, it.ID, task.ID, time.Now().Add(-time.Hour), time.Now()); n != len(before) {
		t.Fatalf("retired %d of %d cards of a withdrawn draft", n, len(before))
	}
	h.Service.inbox.mu.Lock()
	it.Suggestion, it.Agent.Draft = standing, mirror
	h.Service.inbox.mu.Unlock()
}

// The case this was built on: three items the main conversation read back, each still holding a reply draft waiting
// for the owner at an unchanged item version. Filing them was refused because a draft was pending, and nothing else
// could take the drafts away. Read with inbox_get, each shows the two versions the withdrawal needs. One sentence that
// names all three is not read as an instruction about any one of them, so the owner confirms each on its own card;
// withdrawn by those versions, no item offers a draft any more, to the list or to an old app, and each is still open,
// unfiled.
func TestInboxReplyWithdrawClearsThreeReadBackDrafts(t *testing.T) {
	h, lark, first := withdrawHub(t)
	ctx := context.Background()
	now := time.Now()
	others := []*InboxItem{}
	for _, c := range []struct{ id, feed, who, text string }{
		{"lark:f2:200", "f2", "李四", "收到，我明天上午确认之后再回复你，谢谢提醒"},
		{"lark:f3:300", "f3", "王五", "方案我看过了，周三之前给你修改意见"},
	} {
		at := now.Add(-time.Minute).UTC()
		it := &InboxItem{ID: c.id, Source: "lark", Kind: KindDM, Account: "feishu", AccountName: "飞书", Title: c.who, Sender: c.who,
			Last: "1", Count: 1, StartedAt: at, UpdatedAt: at, Tier: TierAction, TriagedAt: "1",
			Lark:       &InboxLark{AccountID: 1, FeedID: c.feed, StartPosition: "1"},
			Agent:      &InboxAgent{State: AgentDrafted, Draft: c.text, DraftedAt: &at},
			Suggestion: &InboxSuggestion{Version: 1, Kind: SuggestReply, Text: c.text, At: at}, SuggestSeq: 1}
		others = append(others, it)
	}
	h.Service.inbox.mu.Lock()
	for _, it := range others {
		h.Service.inbox.items[it.ID] = it
	}
	h.Service.inbox.mu.Unlock()
	all := append([]*InboxItem{first}, others...)

	host := inboxReconcileHost{h.Service}
	filing := func(it *InboxItem) error {
		h.Service.inbox.mu.Lock()
		defer h.Service.inbox.mu.Unlock()
		req, err := inboxreconcile.ParseAndValidateRequest(rawJSON(map[string]string{"item_id": it.ID, "version": inboxVersion(it),
			"reason": "The owner asked to clear it", "evidence_ref": "owner instruction", "resolved_at": time.Now().UTC().Format(time.RFC3339)}), time.Now().Add(time.Second))
		if err != nil {
			t.Fatalf("reconcile request for %s: %v", it.ID, err)
		}
		return inboxreconcile.EvaluateDoneGuard(req, host.snapshotLocked(&h.Service.inbox, it, nil))
	}
	for _, it := range all {
		h.Service.inbox.mu.Lock()
		version := inboxVersion(it)
		h.Service.inbox.mu.Unlock()
		read, err := h.Service.toolInboxGet(ctx, rawJSON(map[string]string{"id": it.ID}))
		if err != nil || !strings.Contains(read, "version: "+version) || !strings.Contains(read, "suggestion_version=1") {
			t.Fatalf("inbox_get of %s does not show what the withdrawal needs: %v\n%s", it.ID, err, read)
		}
		if err := filing(it); err == nil || !strings.Contains(err.Error(), "pending suggestion") {
			t.Fatalf("filing %s with its draft pending: %v", it.ID, err)
		}
	}

	ownerSays(t, h, "把张三、李四、王五这三条回复草稿都清掉")
	for _, it := range all {
		out, err, answerErr := answerWithdrawCard(t, h, replyWithdrawArgs(h, it, 1), true, func(card proto.Interaction) {
			h.Service.inbox.mu.Lock()
			title, pending := it.Title, pendingReplyDraft(it)
			h.Service.inbox.mu.Unlock()
			if pending == nil || !strings.Contains(card.Summary, title) || !strings.Contains(card.Summary, pending.Text) {
				t.Errorf("the card for %s does not show the item and the draft it is about, or the draft went before the answer: %+v", it.ID, card)
			}
		})
		if answerErr != nil {
			t.Fatalf("answer for %s: %v", it.ID, answerErr)
		}
		if err != nil || !strings.Contains(out, "Withdrew reply draft version 1") {
			t.Fatalf("withdraw %s: %q, %v", it.ID, out, err)
		}
	}
	if qs := h.Service.pendingQuestions(); len(qs) != 0 {
		t.Fatalf("a card was left waiting: %+v", qs)
	}
	for _, it := range all {
		h.Service.inbox.mu.Lock()
		listed, text := it.listed(), it.WithdrawnReplies[0].Text
		h.Service.inbox.mu.Unlock()
		if listed.Suggestion != nil || listed.Agent == nil || listed.Agent.Draft != "" || listed.Agent.State == AgentDrafted || listed.DoneAt != nil {
			t.Fatalf("%s still offers a draft or was filed: %+v / %+v", it.ID, listed.Suggestion, listed.Agent)
		}
		if row := storedInboxRow(t, h, it.ID); row.Suggestion != nil || row.Agent == nil || row.Agent.Draft != "" || row.DoneAt != nil {
			t.Fatalf("%s as stored: %+v / %+v", it.ID, row.Suggestion, row.Agent)
		}
		if code, _ := suggestionCall(t, h, it.ID, `{"version":1,"action":"confirm"}`); code != http.StatusConflict {
			t.Fatalf("the old Send of %s: %d", it.ID, code)
		}
		if code, res := inboxCall(t, h.routes(), "POST", "/api/v1/inbox/"+it.ID+"/reply", string(rawJSON(map[string]string{"text": text}))); code != http.StatusConflict ||
			res["code"] != replyDraftWithdrawnCode {
			t.Fatalf("an old app's send of %s: %d %v", it.ID, code, res)
		}
		// The draft no longer stands in the way of filing; whether the item may be filed is the filing rules' own.
		if err := filing(it); err != nil && strings.Contains(err.Error(), "pending suggestion") {
			t.Fatalf("filing %s after the withdrawal: %v", it.ID, err)
		}
		read, err := h.Service.toolInboxGet(ctx, rawJSON(map[string]string{"id": it.ID}))
		if err != nil || strings.Contains(read, "suggestion_version=") || strings.Contains(read, text) {
			t.Fatalf("inbox_get of %s still shows the draft: %v\n%s", it.ID, err, read)
		}
	}
	if len(lark.got) != 0 {
		t.Fatalf("something was sent: %+v", lark.got)
	}
}

// The tool is one the assistant advertises, and its result reaches the caller through the public entry point.
func TestInboxReplyWithdrawIsAdvertised(t *testing.T) {
	h, _, it := withdrawHub(t)
	if !slices.ContainsFunc(h.Service.Tools(context.Background()), func(tool proto.Tool) bool { return tool.Name == inboxReplyWithdrawTool }) {
		t.Fatal("inbox_reply_withdraw is missing from the assistant's tools")
	}
	ownerSays(t, h, "把给张三的那条回复草稿撤回")
	res := h.Service.Tool(context.Background(), ToolCall{Name: inboxReplyWithdrawTool, MachineID: "server", SessionID: "m1", Arguments: replyWithdrawArgs(h, it, 1)})
	text := ""
	for _, c := range res.Content {
		text += c.Text
	}
	if res.IsError || !strings.Contains(text, "Withdrew reply draft version 1") {
		t.Fatalf("through Tool: %+v", res)
	}
}
