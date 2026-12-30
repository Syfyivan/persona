package inboxreconcile

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

const withdrawnWords = "可以，周四下班前把报价发给你"

// Which drafts may be withdrawn. Only a reply draft that is still the version named, on an item that is still the
// version read, with no send that might have gone out; the order is what the caller is told first.
func TestReplyWithdrawGuard(t *testing.T) {
	pending := NewReplyDraftState(true, true, true)
	for _, c := range []struct {
		name  string
		state ReplyDraftState
		want  error
	}{
		{"a pending reply draft", pending, nil},
		{"a send that failed and nobody is retrying", pending.WithAttempt(false, true), nil},
		{"the item moved on", NewReplyDraftState(false, true, true), ErrReplyWithdrawMoved},
		{"the item moved on and the draft was replaced", NewReplyDraftState(false, false, false), ErrReplyWithdrawMoved},
		{"another draft version", NewReplyDraftState(true, false, true), ErrReplyWithdrawStale},
		{"no draft at all", NewReplyDraftState(true, false, false), ErrReplyWithdrawStale},
		{"not a reply draft", NewReplyDraftState(true, true, false), ErrReplyWithdrawKind},
		{"already sent", pending.WithAttempt(true, false), ErrReplyWithdrawSent},
		{"sent, whatever else is recorded", pending.WithAttempt(true, true).WithDoubt(true, true), ErrReplyWithdrawSent},
		{"being sent, or its outcome not known", pending.WithAttempt(false, false), ErrReplyWithdrawBusy},
		{"the same words in doubt under another version", pending.WithDoubt(true, false), ErrReplyWithdrawBusy},
		{"a failed send while the same words are in doubt", pending.WithAttempt(false, true).WithDoubt(true, false), ErrReplyWithdrawBusy},
		{"in doubt before still saving", pending.WithDoubt(true, true), ErrReplyWithdrawBusy},
		{"still being saved", pending.WithDoubt(false, true), ErrReplyWithdrawSave},
	} {
		if got := ReplyWithdrawGuard(c.state); !errors.Is(got, c.want) || c.want == nil && got != nil {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// Which sends a withdrawal refuses afterwards, and which it leaves alone.
func TestWithdrawnReplySendRefused(t *testing.T) {
	now := time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC)
	fresh := []WithdrawnReply{NewWithdrawnReply(withdrawnWords, "lark:f1:100", now.Add(-time.Minute))}
	old := []WithdrawnReply{NewWithdrawnReply(withdrawnWords, "lark:f1:100", now.Add(-WithdrawnReplySendFence))}
	for _, c := range []struct {
		name                    string
		records                 []WithdrawnReply
		fromCard, pending, same bool
		text, target            string
		want                    bool
	}{
		{name: "nothing was withdrawn", text: withdrawnWords, target: "lark:f1:100"},
		{name: "nothing was withdrawn, a card with no draft", fromCard: true, text: withdrawnWords, target: "lark:f1:100"},
		{name: "the withdrawn words at the same position", records: fresh, text: withdrawnWords, target: "lark:f1:100", want: true},
		{name: "the same position, however much later", records: old, text: withdrawnWords, target: "lark:f1:100", want: true},
		{name: "after new messages, at once", records: fresh, text: withdrawnWords, target: "lark:f1:101", want: true},
		{name: "after new messages, once the fence has passed", records: old, text: withdrawnWords, target: "lark:f1:101"},
		{name: "other words", records: fresh, text: "我晚点自己回你", target: "lark:f1:100"},
		{name: "a card of the item with no draft, any words", records: fresh, fromCard: true, text: "别的话", target: "lark:f1:100", want: true},
		{name: "a card while a newer draft stands, its words", records: fresh, fromCard: true, pending: true, same: true, text: withdrawnWords, target: "lark:f1:100"},
		{name: "a card while a newer draft stands, the withdrawn words", records: fresh, fromCard: true, pending: true, text: withdrawnWords, target: "lark:f1:100", want: true},
		{name: "a newer draft with the same words", records: fresh, pending: true, same: true, text: withdrawnWords, target: "lark:f1:100"},
		{name: "a newer draft with other words, the withdrawn ones typed", records: fresh, pending: true, text: withdrawnWords, target: "lark:f1:100", want: true},
	} {
		if got := WithdrawnReplySendRefused(c.records, c.fromCard, c.pending, c.same, c.text, c.target, now); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// What lifts the fence against the processing conversation's own new draft, and what does not.
func TestWithdrawnReplyRedraftRefused(t *testing.T) {
	at := time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC)
	records := []WithdrawnReply{NewWithdrawnReply(withdrawnWords, "lark:f1:100", at)}
	for _, c := range []struct {
		name       string
		records    []WithdrawnReply
		target     string
		instructed []time.Time
		want       bool
	}{
		{name: "the same messages, nothing asked", records: records, target: "lark:f1:100", want: true},
		{name: "nothing was withdrawn", target: "lark:f1:100"},
		{name: "new messages", records: records, target: "lark:f1:101"},
		{name: "the owner asked afterwards", records: records, target: "lark:f1:100", instructed: []time.Time{at.Add(time.Second)}},
		{name: "the owner asked at that moment", records: records, target: "lark:f1:100", instructed: []time.Time{at}},
		{name: "an instruction from before the withdrawal", records: records, target: "lark:f1:100", instructed: []time.Time{at.Add(-time.Second)}, want: true},
		{name: "an earlier and a later instruction", records: records, target: "lark:f1:100", instructed: []time.Time{at.Add(-time.Hour), at.Add(time.Hour)}},
		{name: "withdrawn twice, asked between the two", target: "lark:f1:100", instructed: []time.Time{at.Add(time.Minute)}, want: true,
			records: []WithdrawnReply{records[0], NewWithdrawnReply("另一版", "lark:f1:100", at.Add(time.Hour))}},
	} {
		if got := WithdrawnReplyRedraftRefused(c.records, c.target, c.instructed); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// The owner's words that withdraw a draft without a confirmation card: a plain instruction that points at this draft
// (its id, a name of it, a quote of it), at no other pending draft, and says nothing else. A negation, a second
// target, a "keep", reported speech, a question, a condition or another request beside it all leave it to the card.
func TestOwnerNamedReplyWithdrawal(t *testing.T) {
	zhang := NewReplyWithdrawTarget("lark:f1:100", "张三", "张三", "", withdrawnWords)
	li := NewReplyWithdrawTarget("lark:f2:7", "李四", "李四", "", "收到，我明天上午确认之后再回复你，谢谢提醒")
	team := NewReplyWithdrawTarget("lark:f3:9", "张三的团队", "", "张三的团队", "大家好，这周的例会改到周五下午三点")
	namesake := NewReplyWithdrawTarget("mail:42", "张三", "张三", "", "邮件已经收到，附件我看完之后答复")
	english := NewReplyWithdrawTarget("lark:f4:3", "Zhang San", "Zhang San", "", "Sure, I will send the quote over by Thursday evening.")
	japanese := NewReplyWithdrawTarget("lark:f5:1", "田中さん", "田中さん", "", "承知しました。木曜日の夕方までにお見積りをお送りします。")
	twin := NewReplyWithdrawTarget("lark:f6:2", "王五", "王五", "", withdrawnWords)
	generic := NewReplyWithdrawTarget("lark:f7:1", "回复草稿", "", "Inbox", "这周的周报我周五发你")
	for _, c := range []struct {
		name   string
		texts  []string
		target ReplyWithdrawTarget
		others []ReplyWithdrawTarget
		want   bool
	}{
		{"names the sender", []string{"把给张三的那条回复草稿撤回"}, zhang, []ReplyWithdrawTarget{li}, true},
		{"names the sender, with a please", []string{"请撤回给张三的回复"}, zhang, []ReplyWithdrawTarget{li}, true},
		{"says it is not to be sent", []string{"张三那条不发了"}, zhang, []ReplyWithdrawTarget{li}, true},
		{"says both, in two clauses", []string{"张三那条别发了，撤掉"}, zhang, []ReplyWithdrawTarget{li}, true},
		{"names the id", []string{"Withdraw the draft on lark:f1:100"}, zhang, []ReplyWithdrawTarget{li, namesake}, true},
		{"quotes the draft", []string{"不要发“可以，周四下班前把报价发给你”这条"}, zhang, []ReplyWithdrawTarget{li}, true},
		{"English", []string{"Please don't send the reply to Zhang San"}, english, []ReplyWithdrawTarget{li}, true},
		{"English, a typographic apostrophe", []string{"Please don’t send the reply to Zhang San"}, english, []ReplyWithdrawTarget{li}, true},
		{"English, whatever the case and spacing", []string{"WITHDRAW   the reply to\nzhang san"}, english, []ReplyWithdrawTarget{li}, true},
		{"Japanese", []string{"田中さんへの返信は取り下げてください"}, japanese, []ReplyWithdrawTarget{li}, true},

		{"no withdrawal word", []string{"张三那条草稿怎么样了"}, zhang, []ReplyWithdrawTarget{li}, false},
		{"a withdrawal word and no item", []string{"把那条草稿撤回"}, zhang, []ReplyWithdrawTarget{li}, false},
		{"names another item only", []string{"把给李四的回复草稿撤回"}, zhang, []ReplyWithdrawTarget{li}, false},
		{"a name two pending drafts share", []string{"把给张三的回复草稿撤回"}, zhang, []ReplyWithdrawTarget{namesake}, false},
		{"a name inside another pending draft's name", []string{"把张三的团队那条撤回"}, zhang, []ReplyWithdrawTarget{team}, false},
		{"the longer name is not taken for the shorter either", []string{"把张三的团队那条撤回"}, team, []ReplyWithdrawTarget{zhang}, false},
		{"a name that is only filler words", []string{"把回复草稿撤回"}, generic, nil, false},
		{"a quote too short to tell", []string{"不要发“可以，周四”这条"}, zhang, []ReplyWithdrawTarget{li}, false},
		{"a quote two pending drafts share", []string{"不要发“可以，周四下班前把报价发给你”这条"}, zhang, []ReplyWithdrawTarget{twin}, false},
		{"an id inside a longer id", []string{"withdraw lark:f1:1000"}, zhang, nil, false},

		{"told not to withdraw it", []string{"不要撤回张三的草稿"}, zhang, nil, false},
		{"told not to withdraw it, another way", []string{"别撤回张三那条"}, zhang, nil, false},
		{"told to hold it for now", []string{"先别发张三那条"}, zhang, nil, false},
		{"withdrawn and taken back in one breath", []string{"张三那条撤回，不对，别撤"}, zhang, nil, false},
		{"one withdrawn and one kept", []string{"撤回张三的，保留李四的"}, zhang, nil, false},
		{"one withdrawn and one kept, both pending", []string{"撤回张三的，保留李四的"}, zhang, []ReplyWithdrawTarget{li}, false},
		{"two drafts in one instruction", []string{"把张三和李四的草稿都撤回"}, zhang, []ReplyWithdrawTarget{li}, false},
		{"two drafts in one instruction, the other one", []string{"把张三和李四的草稿都撤回"}, li, []ReplyWithdrawTarget{zhang}, false},
		{"what someone else asked for", []string{"李四让我把张三那条撤回"}, zhang, nil, false},
		{"what the sender said", []string{"张三说把那条草稿撤回"}, zhang, nil, false},
		{"a question", []string{"张三那条要不要撤回"}, zhang, nil, false},
		{"a question that holds a withdrawal phrase", []string{"张三那条要不要发"}, zhang, nil, false},
		{"the same question, asked of themselves", []string{"我要不要发张三那条"}, zhang, nil, false},
		{"a question about sending", []string{"张三那条发不发了"}, zhang, nil, false},
		{"a withdrawal that may have happened", []string{"张三那条撤了"}, zhang, nil, false},
		{"a question, by its particle", []string{"张三那条撤回吗"}, zhang, nil, false},
		{"a question, by its mark", []string{"张三那条撤回？"}, zhang, nil, false},
		{"a report that it was done, not an instruction", []string{"张三那条撤回了"}, zhang, nil, false},
		{"a condition", []string{"如果张三还没回就撤回张三那条"}, zhang, nil, false},
		{"another request beside it", []string{"把张三那条撤回，然后帮我订会议室"}, zhang, nil, false},
		{"an earlier message of the turn says to wait", []string{"先等等", "张三那条撤掉"}, zhang, []ReplyWithdrawTarget{li}, false},
		{"English, told not to", []string{"Don't withdraw the reply to Zhang San"}, english, nil, false},
		{"English, one withdrawn and one kept", []string{"Withdraw the reply to Zhang San and keep the one to Li Si"}, english, nil, false},
		{"English, what the sender said", []string{"Zhang San said to withdraw the draft"}, english, nil, false},
		{"Japanese, told not to", []string{"田中さんへの返信は取り下げないでください"}, japanese, nil, false},

		{"no words", nil, zhang, nil, false},
		{"only spaces", []string{"  ", "\n"}, zhang, nil, false},
		{"too long to be only an instruction", []string{"把给张三的回复草稿撤回。" + strings.Repeat("转发的内容。", 80)}, zhang, nil, false},
	} {
		if got := OwnerNamedReplyWithdrawal(c.texts, c.target, c.others); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// The tool names one item at one version and one draft version; anything less is refused before a lock is taken.
func TestParseReplyWithdrawArgs(t *testing.T) {
	id, itemVersion, version, err := ParseReplyWithdrawArgs(json.RawMessage(`{"item_id":" lark:f1:100 ","version":" 0123456789ab ","suggestion_version":2}`))
	if err != nil || id != "lark:f1:100" || itemVersion != "0123456789ab" || version != 2 {
		t.Fatalf("%q %q %d %v", id, itemVersion, version, err)
	}
	for _, args := range []string{
		`{}`,
		`{"version":"0123456789ab","suggestion_version":1}`,
		`{"item_id":"lark:f1:100","suggestion_version":1}`,
		`{"item_id":"lark:f1:100","version":"0123456789ab"}`,
		`{"item_id":"lark:f1:100","version":"0123456789ab","suggestion_version":0}`,
		`{"item_id":"lark:f1:100","version":"0123456789ab","suggestion_version":-1}`,
		`{"item_id":"  ","version":"0123456789ab","suggestion_version":1}`,
	} {
		if _, _, _, err := ParseReplyWithdrawArgs(json.RawMessage(args)); err == nil || !strings.Contains(err.Error(), "are required") {
			t.Errorf("%s: %v", args, err)
		}
	}
	for _, args := range []string{`[`, `{"item_id":7}`, `{"item_id":"a","version":"b","suggestion_version":"1"}`} {
		if _, _, _, err := ParseReplyWithdrawArgs(json.RawMessage(args)); err == nil || !strings.HasPrefix(err.Error(), "arguments: ") {
			t.Errorf("%s: %v", args, err)
		}
	}
}

func TestReplyWithdrawResult(t *testing.T) {
	if got := ReplyWithdrawResult("lark:f1:100", 2, false); !strings.Contains(got, "Withdrew reply draft version 2 of inbox item lark:f1:100") ||
		!strings.Contains(got, "nothing was sent") {
		t.Errorf("withdrawn: %q", got)
	}
	if got := ReplyWithdrawResult("lark:f1:100", 2, true); !strings.Contains(got, "version 2 of inbox item lark:f1:100 was already withdrawn") {
		t.Errorf("already: %q", got)
	}
}

// The confirmation card carries the versions the approval is for and a bounded copy of the draft.
func TestReplyWithdrawCardInput(t *testing.T) {
	var got struct {
		ItemID            string  `json:"item_id"`
		Version           string  `json:"version"`
		SuggestionVersion int     `json:"suggestion_version"`
		Title             *string `json:"title"`
		Draft             string  `json:"draft"`
	}
	if err := json.Unmarshal(ReplyWithdrawCardInput("lark:f1:100", "0123456789ab", 2, "张三", withdrawnWords), &got); err != nil {
		t.Fatal(err)
	}
	if got.ItemID != "lark:f1:100" || got.Version != "0123456789ab" || got.SuggestionVersion != 2 || got.Title == nil || *got.Title != "张三" ||
		got.Draft != withdrawnWords {
		t.Errorf("%+v", got)
	}
	got.Title = nil
	long := strings.Repeat("报价", 400) // 2,400 bytes, a rune every three
	if err := json.Unmarshal(ReplyWithdrawCardInput("lark:f1:100", "0123456789ab", 2, "", long), &got); err != nil {
		t.Fatal(err)
	}
	if got.Title != nil || got.Draft != strings.Repeat("报价", 100)+"…" {
		t.Errorf("a long draft with no title: title %v, draft %d bytes %q", got.Title, len(got.Draft), got.Draft)
	}
	odd := "a" + strings.Repeat("报", 300) // byte 600 falls inside a rune
	if err := json.Unmarshal(ReplyWithdrawCardInput("lark:f1:100", "0123456789ab", 2, "", odd), &got); err != nil {
		t.Fatal(err)
	}
	if got.Draft != "a"+strings.Repeat("报", 199)+"…" {
		t.Errorf("a cut inside a rune: %d bytes %q", len(got.Draft), got.Draft)
	}
}

// A retired card keeps nothing that sends: no draft, withdrawn, dismissed. A discard the owner made stays theirs.
func TestRetiredCardBody(t *testing.T) {
	at := time.Date(2026, 12, 30, 9, 0, 0, 123456000, time.UTC)
	read := func(raw json.RawMessage) map[string]any {
		t.Helper()
		var out map[string]any
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	stamp := at.Format(time.RFC3339Nano)

	raw, ok, err := RetiredCardBody(json.RawMessage(`{"draft":"`+withdrawnWords+`","from":"张三","item_id":"lark:f1:100"}`), "", "wdr_1", at)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	got := read(raw)
	if got["draft"] != "" || got["withdrawn_at"] != stamp || got["dismissal_id"] != "wdr_1" || got["dismissed_at"] != stamp ||
		got["dismissal_updated_at"] != stamp || got["from"] != "张三" || got["item_id"] != "lark:f1:100" || strings.Contains(string(raw), withdrawnWords) {
		t.Errorf("a card still showing: %s", raw)
	}

	// A newer draft with other words stands on the item: this card still copies the withdrawn one.
	raw, ok, err = RetiredCardBody(json.RawMessage(`{"draft":"`+withdrawnWords+`","dismissal_id":"dsm_9","dismissed_at":"2026-12-30T08:00:00Z"}`), "改到周五再发", "wdr_1", at)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	got = read(raw)
	if got["draft"] != "" || got["withdrawn_at"] != stamp || got["dismissal_id"] != "dsm_9" || got["dismissed_at"] != "2026-12-30T08:00:00Z" ||
		got["dismissal_updated_at"] != stamp {
		t.Errorf("a card the owner had discarded: %s", raw)
	}

	raw, ok, err = RetiredCardBody(json.RawMessage(`{"draft":"x","dismissal_id":"","dismissed_at":null}`), "", "wdr_2", at)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	if got = read(raw); got["dismissal_id"] != "wdr_2" || got["dismissed_at"] != stamp {
		t.Errorf("an empty dismissal id: %s", raw)
	}

	// A card that copies the draft pending on the item now belongs to that draft, whatever the white space around it.
	for _, standing := range []string{withdrawnWords, "  " + withdrawnWords + "\n"} {
		for _, body := range []string{`{"draft":"` + withdrawnWords + `","item_id":"lark:f1:100"}`, `{"draft":" ` + withdrawnWords + ` "}`} {
			if raw, ok, err := RetiredCardBody(json.RawMessage(body), standing, "wdr_3", at); err != nil || ok || raw != nil {
				t.Errorf("a card of the standing draft %q, body %s: %s %v %v", standing, body, raw, ok, err)
			}
		}
	}
	// A card with no draft left on it copies nothing, so no standing draft keeps it.
	if raw, ok, err = RetiredCardBody(json.RawMessage(`{"draft":"","item_id":"lark:f1:100"}`), withdrawnWords, "wdr_4", at); err != nil || !ok {
		t.Errorf("a card with no draft: %s %v %v", raw, ok, err)
	}

	for _, body := range []string{``, `null`, `[]`, `"draft"`, `{"draft":`} {
		if raw, ok, err := RetiredCardBody(json.RawMessage(body), "", "wdr_1", at); err == nil || ok {
			t.Errorf("%q: %s %v", body, raw, ok)
		}
	}
}
