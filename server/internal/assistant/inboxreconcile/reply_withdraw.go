package inboxreconcile

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// Withdrawing one pending reply draft on the owner's word (docs/assistant/inbox.md "Withdrawing a reply draft"): the
// decisions that need only facts about the item, kept here so they are tested without the Inbox itself. The assistant
// reads the facts under the item's lock and makes the change (inbox_reply_withdraw.go in the root package).
//
// A reply draft waiting on an item is its current reply suggestion. It used to leave only by being confirmed, rejected
// (which asks the processing conversation for a rewrite), replaced by a newer suggestion, or by filing the whole item.
// A withdrawal removes exactly that one draft version: the item stays open with its messages, tier, tasks, follow-up
// and chain. What it has to hold against:
//
//   - A send of the same draft. Every reply of an item goes out under the item's send lease, and a confirmed
//     suggestion reserves its attempt first. A withdrawal takes the same lease and refuses a version whose attempt is
//     sending, in doubt or sent (ReplyWithdrawGuard), so a withdrawal and a send of one draft never both succeed.
//   - The copies of the draft. The versioned suggestion and the mirror old apps read are cleared, and the message
//     cards about the item are retired (RetiredCardBody). The item remembers what was withdrawn, and the send path
//     refuses a stale button that posts those words, or a card of the item while no newer draft stands
//     (WithdrawnReplySendRefused).
//   - The same draft coming back by itself. The processing conversation's own new reply draft for the messages the
//     withdrawn one answered is refused until new messages arrive or the owner asks again
//     (WithdrawnReplyRedraftRefused).
//   - The model asking in the owner's name. Only the owner's own words of the turn count, and only when they ask for a
//     withdrawal and point at that one draft (OwnerNamedReplyWithdrawal); anything else is for the owner to confirm.

// Why a named reply draft cannot be withdrawn now. Each says that nothing was changed: the model reads it.
var (
	ErrReplyWithdrawMoved = errors.New("the item changed since it was read (new messages arrived), so its version no longer matches; nothing was changed: read the item again before deciding")
	ErrReplyWithdrawStale = errors.New("the item's pending reply draft is not that version (it was replaced, sent, rejected or cleared); nothing was changed: read the item again before deciding")
	ErrReplyWithdrawKind  = errors.New("the item's current suggestion is not a pending reply draft; nothing was changed")
	ErrReplyWithdrawBusy  = errors.New("that reply is being sent or its delivery is not known yet; nothing was changed, and it must not be withdrawn or sent again until its outcome is known")
	ErrReplyWithdrawSent  = errors.New("that reply was already sent; nothing was changed")
	ErrReplyWithdrawSave  = errors.New("that draft is still being saved; nothing was changed: try again in a moment")
	ErrReplyWithdrawFiled = errors.New("the item is already filed, so it has no pending reply draft; nothing was changed")
)

// ErrReplyDraftWithdrawn refuses a send that would bring a withdrawn draft back.
var ErrReplyDraftWithdrawn = errors.New("that reply draft was withdrawn on the owner's instruction, so it was not sent")

// ReplyRedraftWithdrawn is what the processing conversation is told when its new reply draft is refused because the
// owner had the draft for the same messages withdrawn.
const ReplyRedraftWithdrawn = "the owner had the reply draft for these messages withdrawn, so another reply draft for the same messages was not submitted; nothing was written. Do not draft a reply again unless new messages arrive or the owner asks for one; end this turn"

// WithdrawnRepliesKept bounds the withdrawals an item remembers, the newest kept.
const WithdrawnRepliesKept = 8

// ReplyWithdrawProposalStale says whether err means the draft a confirmation card proposed to withdraw is no longer
// the one on the item: new messages, a draft replaced, sent or cleared, or a filed item while the owner read the card.
// Approving it then is approving another proposal, so the card ends as stale.
func ReplyWithdrawProposalStale(err error) bool {
	return errors.Is(err, ErrReplyWithdrawMoved) || errors.Is(err, ErrReplyWithdrawStale) || errors.Is(err, ErrReplyWithdrawKind) ||
		errors.Is(err, ErrReplyWithdrawFiled)
}

// WithdrawnReplySendFence is how long a withdrawn draft's exact words stay refused as a direct reply after the item
// moved on to newer messages: the time an app that has not refreshed may still show them.
const WithdrawnReplySendFence = 30 * time.Minute

// ReplyDraftState is what an item says about the reply draft a withdrawal names, read under the item's lock.
type ReplyDraftState struct {
	itemAsRead, current, replyDraft bool
	attempted, sent, knownFailure   bool
	inDoubt, saving                 bool
}

// NewReplyDraftState starts from the three things the call named: the item is still the version the caller read, its
// current suggestion is the version named, and that suggestion is a reply draft (not a hand-back, not another kind).
func NewReplyDraftState(itemAsRead, current, replyDraft bool) ReplyDraftState {
	return ReplyDraftState{itemAsRead: itemAsRead, current: current, replyDraft: replyDraft}
}

// WithAttempt records that a send of this version was reserved: whether it went out, and whether it is a failure
// nobody is retrying (the only attempt whose outcome is known to be "nothing went out").
func (s ReplyDraftState) WithAttempt(sent, knownFailure bool) ReplyDraftState {
	s.attempted, s.sent, s.knownFailure = true, sent, knownFailure
	return s
}

// WithDoubt records that the same words to the same target are still in doubt under another version, and that the
// draft's first save has not finished.
func (s ReplyDraftState) WithDoubt(inDoubt, saving bool) ReplyDraftState {
	s.inDoubt, s.saving = inDoubt, saving
	return s
}

// ReplyWithdrawGuard says why the draft cannot be withdrawn now, nil when it can. It fails closed: a send in any state
// other than a known failure keeps the draft.
func ReplyWithdrawGuard(s ReplyDraftState) error {
	switch {
	case !s.itemAsRead:
		return ErrReplyWithdrawMoved
	case !s.current:
		return ErrReplyWithdrawStale
	case !s.replyDraft:
		return ErrReplyWithdrawKind
	case s.attempted && s.sent:
		return ErrReplyWithdrawSent
	case s.attempted && !s.knownFailure, s.inDoubt:
		return ErrReplyWithdrawBusy
	case s.saving:
		return ErrReplyWithdrawSave
	}
	return nil
}

// WithdrawnReply is one withdrawal an item remembers: the draft's words as they stood (trimmed), the reply target they
// answered, and when they were withdrawn.
type WithdrawnReply struct {
	text, sourceOf string
	at             time.Time
}

func NewWithdrawnReply(text, sourceOf string, at time.Time) WithdrawnReply {
	return WithdrawnReply{text: text, sourceOf: sourceOf, at: at}
}

// WithdrawnReplySendRefused says whether a send would bring a withdrawn draft back. fromCard is "Send" on a message
// card of the item, which is only ever a copy of a draft: refused while no reply draft is pending. Otherwise text
// (trimmed) is refused when it is a withdrawn draft's words and the item still stands where that draft answered it
// (target), or the withdrawal is younger than WithdrawnReplySendFence. The words of the draft pending now
// (sameAsDraft) are that draft's, and send.
func WithdrawnReplySendRefused(records []WithdrawnReply, fromCard, draftPending, sameAsDraft bool, text, target string, now time.Time) bool {
	if len(records) == 0 {
		return false
	}
	if fromCard && !draftPending {
		return true
	}
	if draftPending && sameAsDraft {
		return false
	}
	for _, r := range records {
		if r.text == text && (r.sourceOf == target || now.Sub(r.at) < WithdrawnReplySendFence) {
			return true
		}
	}
	return false
}

// WithdrawnReplyRedraftRefused says whether the processing conversation's own new reply draft is for a position
// (target) whose draft the owner had withdrawn, with no request from the owner since: instructed are the times the
// owner told the item something ("try again" included).
func WithdrawnReplyRedraftRefused(records []WithdrawnReply, target string, instructed []time.Time) bool {
	for _, r := range records {
		if r.sourceOf != target {
			continue
		}
		asked := false
		for _, at := range instructed {
			if !at.Before(r.at) {
				asked = true
				break
			}
		}
		if !asked {
			return true
		}
	}
	return false
}

// ReplyWithdrawTool is the tool the main conversation withdraws one pending reply draft with.
const ReplyWithdrawTool = "inbox_reply_withdraw"

// What the tool answers when the owner declines the confirmation card, or leaves it unanswered.
const (
	ReplyWithdrawDenied     = "The owner declined: the reply draft was not withdrawn and nothing changed."
	ReplyWithdrawUnanswered = "The owner has not answered the confirmation: the reply draft was not withdrawn and nothing changed. Do not withdraw it another way."
)

// ErrReplyWithdrawCaller refuses every caller but the main conversation.
var ErrReplyWithdrawCaller = errors.New(ReplyWithdrawTool + " is only available in Persona's main conversation, on the owner's own instruction; nothing was changed")

// ParseReplyWithdrawArgs reads the tool's arguments: the item, the item version the caller read (inbox_get's version)
// and the draft version (its suggestion_version). All three are required: a withdrawal never guesses which draft.
func ParseReplyWithdrawArgs(args json.RawMessage) (id, itemVersion string, version int, err error) {
	var a struct {
		ItemID            string `json:"item_id"`
		Version           string `json:"version"`
		SuggestionVersion int    `json:"suggestion_version"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return "", "", 0, fmt.Errorf("arguments: %v", err)
	}
	id, itemVersion = strings.TrimSpace(a.ItemID), strings.TrimSpace(a.Version)
	if id == "" || itemVersion == "" || a.SuggestionVersion <= 0 {
		return "", "", 0, errors.New("item_id, version and suggestion_version are required: read the item with inbox_get and pass the version and suggestion_version it shows")
	}
	return id, itemVersion, a.SuggestionVersion, nil
}

// ReplyWithdrawResult is what the tool answers the model: the draft was withdrawn now, or (already) had been before.
func ReplyWithdrawResult(id string, version int, already bool) string {
	if already {
		return fmt.Sprintf("Reply draft version %d of inbox item %s was already withdrawn; nothing changed.", version, id)
	}
	return fmt.Sprintf("Withdrew reply draft version %d of inbox item %s: nothing was sent, and the item, its messages, its tier and its tasks are unchanged. "+
		"No new draft is made for the same messages unless the owner asks for one.", version, id)
}

// replyWithdrawCardDraftMax bounds the draft a confirmation card carries, in bytes cut at a rune.
const replyWithdrawCardDraftMax = 600

// ReplyWithdrawCardInput is what the confirmation card carries of the proposal: the item and the two versions the
// approval is for, and the draft the owner is asked about.
func ReplyWithdrawCardInput(id, itemVersion string, version int, title, draft string) json.RawMessage {
	if len(draft) > replyWithdrawCardDraftMax {
		cut := replyWithdrawCardDraftMax
		for cut > 0 && !utf8.RuneStart(draft[cut]) {
			cut--
		}
		draft = draft[:cut] + "…"
	}
	raw, _ := json.Marshal(struct {
		ItemID            string `json:"item_id"`
		Version           string `json:"version"`
		SuggestionVersion int    `json:"suggestion_version"`
		Title             string `json:"title,omitempty"`
		Draft             string `json:"draft"`
	}{id, itemVersion, version, title, draft})
	return raw
}

// RetiredCardBody is a message card's body once its draft was withdrawn: no copy of the draft, withdrawn at at, and
// dismissed. A card the owner had already discarded keeps that decision's id and time; one still showing is given
// dismissalID. Every other field stays as it was.
func RetiredCardBody(body json.RawMessage, dismissalID string, at time.Time) (json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, err
	}
	if fields == nil {
		return nil, errors.New("the card has no body")
	}
	var discarded string
	_ = json.Unmarshal(fields["dismissal_id"], &discarded)
	if discarded == "" {
		fields["dismissal_id"], _ = json.Marshal(dismissalID)
		fields["dismissed_at"], _ = json.Marshal(at)
	}
	fields["dismissal_updated_at"], _ = json.Marshal(at)
	fields["withdrawn_at"], _ = json.Marshal(at)
	fields["draft"] = json.RawMessage(`""`)
	return json.Marshal(fields)
}

// ReplyWithdrawTarget is what the owner's words can point at an item's pending reply draft by.
type ReplyWithdrawTarget struct {
	id, title, sender, where, draft string
}

func NewReplyWithdrawTarget(id, title, sender, where, draft string) ReplyWithdrawTarget {
	return ReplyWithdrawTarget{id: id, title: title, sender: sender, where: where, draft: draft}
}

// withdrawalWords are the ways of asking for a draft back, or for it not to go out, that count as the instruction.
// Lower case; matched as substrings of the owner's own words.
var withdrawalWords = []string{
	"撤回", "撤掉", "撤销", "撤下", "撤了", "撤稿", "收回", "丢掉", "丢弃", "清掉", "别发", "不要发", "不用发", "不发了", "取消发送", // i18n-ignore: the owner's words
	"withdraw", "retract", "take back", "take it back", "pull back", "unsend", "discard", "don't send", "do not send", "dont send",
	"取り下げ", "取り消", "破棄", "送らない", "送信しない", // i18n-ignore: the owner's words
}

const (
	replyWithdrawNameMin  = 2   // runes of a title, sender or chat name that count as naming it
	replyWithdrawQuoteMin = 12  // runes of the draft the owner must quote for the quote to name it
	replyWithdrawQuoteMax = 600 // runes of the draft a quote is looked for in
	// replyWithdrawWordsMax bounds the owner's words read as an instruction. Longer text is likelier to carry
	// something pasted or forwarded in it, whose words are not the owner's instruction: the owner confirms instead.
	replyWithdrawWordsMax = 400
)

func foldWords(s string) string { return strings.Join(strings.Fields(strings.ToLower(s)), " ") }

// foundIn says how words (folded) point at t: by its id, by which of its title, sender and chat name (folded), and by
// a run of its draft.
func (t ReplyWithdrawTarget) foundIn(words string) (byID bool, names []string, quoted bool) {
	if id := foldWords(t.id); id != "" && strings.Contains(words, id) {
		byID = true
	}
	for _, name := range []string{t.title, t.sender, t.where} {
		if name = foldWords(name); utf8.RuneCountInString(name) >= replyWithdrawNameMin && strings.Contains(words, name) {
			names = append(names, name)
		}
	}
	draft := []rune(foldWords(t.draft))
	if len(draft) > replyWithdrawQuoteMax {
		draft = draft[:replyWithdrawQuoteMax]
	}
	for i := 0; i+replyWithdrawQuoteMin <= len(draft) && !quoted; i++ {
		quoted = strings.Contains(words, string(draft[i:i+replyWithdrawQuoteMin]))
	}
	return byID, names, quoted
}

// OwnerNamedReplyWithdrawal says whether the owner's own words of this turn (texts) ask for a withdrawal and point at
// target in a way that fits no other pending reply draft (others): its id, a name of it that no other named draft
// shares, or a quote of its draft that fits no other. Anything short of that is for the owner to confirm on a card.
func OwnerNamedReplyWithdrawal(texts []string, target ReplyWithdrawTarget, others []ReplyWithdrawTarget) bool {
	words := foldWords(strings.Join(texts, "\n"))
	if words == "" || utf8.RuneCountInString(words) > replyWithdrawWordsMax {
		return false
	}
	asked := false
	for _, w := range withdrawalWords {
		if strings.Contains(words, w) {
			asked = true
			break
		}
	}
	if !asked {
		return false
	}
	byID, names, quoted := target.foundIn(words)
	if byID {
		return true
	}
	var otherNames []string
	otherQuoted := false
	for _, o := range others {
		_, n, q := o.foundIn(words)
		otherNames, otherQuoted = append(otherNames, n...), otherQuoted || q
	}
	for _, name := range names {
		shared := false
		for _, o := range otherNames {
			if strings.Contains(o, name) || strings.Contains(name, o) {
				shared = true // "Zhang San" also fits "Zhang San's team": which one is the owner's to say
				break
			}
		}
		if !shared {
			return true
		}
	}
	return quoted && !otherQuoted
}
