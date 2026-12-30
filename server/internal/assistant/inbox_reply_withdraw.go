package assistant

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	approvalops "github.com/nwverse/persona/server/internal/approval"
	"github.com/nwverse/persona/server/internal/assistant/inboxreconcile"
	"github.com/nwverse/persona/server/internal/assistant/inboxsend"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

// Withdrawing one pending Inbox reply draft on the owner's word (docs/assistant/inbox.md "Withdrawing a reply
// draft"). What a withdrawal holds against, and every decision that needs only facts about the item, is in
// inboxreconcile/reply_withdraw.go with its tests. This file reads those facts under the item's locks, makes the
// change and retires the copies.

// ChainWithdrawn is the chain entry of a reply draft withdrawn on the owner's instruction. It is outside the contract
// table: apps draw an unknown kind from its text with a generic icon.
const ChainWithdrawn = "withdrawn"

const (
	inboxReplyWithdrawTool   = inboxreconcile.ReplyWithdrawTool
	inboxReplyWithdrawnEvent = "inbox_reply_withdrawn"
	// replyDraftWithdrawnCode is the wire code of a send refused because its draft was withdrawn.
	replyDraftWithdrawnCode = "reply_draft_withdrawn"
)

var (
	// errReplyDraftWithdrawn refuses a send that would bring a withdrawn draft back. POST /api/v1/inbox/{id}/reply
	// answers it 409 with replyDraftWithdrawnCode and nothing delivered.
	errReplyDraftWithdrawn = inboxreconcile.ErrReplyDraftWithdrawn
	// errReplyRedraftWithdrawn answers the processing conversation in inbox_suggest's own error family, so it reaches
	// the model as written.
	errReplyRedraftWithdrawn = errSuggestion{inboxreconcile.ReplyRedraftWithdrawn}
)

// inboxWithdrawnReply is one reply draft withdrawn from an item: persisted with the item, never listed. Text is the
// draft as it stood, trimmed (what a stale send button would post). SourceOf is the reply target it answered
// (suggestionReplyTarget): the position no new draft is made for unasked.
type inboxWithdrawnReply struct {
	Version  int       `json:"version"`
	Text     string    `json:"text"`
	SourceOf string    `json:"source_of,omitempty"`
	At       time.Time `json:"at"`
}

// inboxReplyWithdrawal is what one withdrawal did.
type inboxReplyWithdrawal struct {
	item    InboxItem // the item as listed afterwards
	version int
	already bool // that version was withdrawn before: nothing changed now
	cards   int  // message cards retired with it
}

// withdrawnReply is the item's record of version's withdrawal, nil for none. Under b.mu.
func withdrawnReply(it *InboxItem, version int) *inboxWithdrawnReply {
	for i := range it.WithdrawnReplies {
		if it.WithdrawnReplies[i].Version == version {
			return &it.WithdrawnReplies[i]
		}
	}
	return nil
}

// withdrawnRecords are the item's withdrawals as inboxreconcile reads them. Under b.mu.
func withdrawnRecords(it *InboxItem) []inboxreconcile.WithdrawnReply {
	out := make([]inboxreconcile.WithdrawnReply, 0, len(it.WithdrawnReplies))
	for _, r := range it.WithdrawnReplies {
		out = append(out, inboxreconcile.NewWithdrawnReply(r.Text, r.SourceOf, r.At))
	}
	return out
}

// pendingReplyDraft is the item's current suggestion when it is a reply draft the owner could send. Under b.mu.
func pendingReplyDraft(it *InboxItem) *InboxSuggestion {
	if g := currentSuggestion(it); g != nil && g.Kind == SuggestReply && !g.Handback {
		return g
	}
	return nil
}

// replyWithdrawGuard says why version of the item's reply draft cannot be withdrawn now, nil when it can. itemVersion
// is the item as the caller read it (inboxVersion). Under b.mu.
func replyWithdrawGuard(it *InboxItem, itemVersion string, version int) error {
	g := currentSuggestion(it)
	if g == nil || g.Version != version {
		return inboxreconcile.ReplyWithdrawGuard(inboxreconcile.NewReplyDraftState(inboxVersion(it) == itemVersion, false, false))
	}
	st := inboxreconcile.NewReplyDraftState(inboxVersion(it) == itemVersion, true, g.Kind == SuggestReply && !g.Handback)
	if a := suggestionAttempt(it, g.Version); a != nil {
		st = st.WithAttempt(a.Status == suggestionSent, a.Status == suggestionFailed && !a.active)
	}
	// In doubt: the same words to the same target, still unsettled under another version.
	return inboxreconcile.ReplyWithdrawGuard(st.WithDoubt(uncertainReplyOperation(it, g, g.Text, true) != nil, g.ReplyPublicationPending))
}

// replyWithdrawCheck says whether version of it's reply draft was withdrawn before and is not current again
// (already), or why it cannot be withdrawn now. it is nil for an unknown item. Under b.mu.
func replyWithdrawCheck(b *inboxBook, it *InboxItem, vis *assistantwire.InboxVisibilityConfig, itemVersion string, version int) (already bool, err error) {
	if it == nil || inboxVisibilityWithMembersExcludedLocked(b, it, vis) {
		return false, errNoInboxItem
	}
	if g := currentSuggestion(it); withdrawnReply(it, version) != nil && (g == nil || g.Version != version) {
		return true, nil
	}
	if !it.open() {
		return false, inboxreconcile.ErrReplyWithdrawFiled
	}
	return false, replyWithdrawGuard(it, itemVersion, version)
}

// replyWithdrawVisibility is the Inbox's visibility setting read fresh: a withdrawal never acts on a stale one.
func (s *Service) replyWithdrawVisibility(ctx context.Context) (*assistantwire.InboxVisibilityConfig, error) {
	if err := s.inboxReady(ctx); err != nil {
		return nil, err
	}
	cfg, err := s.inboxConfigFresh(ctx)
	if err != nil {
		return nil, fmt.Errorf("the Inbox configuration could not be read, so nothing was changed: %w", err)
	}
	return cfg.Visibility, nil
}

// withdrawInboxReply withdraws version of item id's pending reply draft and nothing else, while the item is still at
// itemVersion. by is the conversation that carried the owner's instruction, for the chain. The caller has already
// established that the owner asked for it.
func (s *Service) withdrawInboxReply(ctx context.Context, id, itemVersion string, version int, by SessionRef) (inboxReplyWithdrawal, error) {
	vis, err := s.replyWithdrawVisibility(ctx)
	if err != nil {
		return inboxReplyWithdrawal{}, err
	}
	b := &s.inbox
	b.mu.Lock()
	known := b.items[id] != nil
	b.mu.Unlock()
	if !known {
		return inboxReplyWithdrawal{}, errNoInboxItem
	}
	// The lease every reply of the item goes out under: a send already out finishes first, and one that comes after
	// finds the draft gone.
	lease, _ := b.replies.LoadOrStore(id, inboxsend.NewLease(nil))
	once := lease.(*inboxReply)
	once.Acquire()
	held := true
	release := func() {
		if held {
			held = false
			once.Release()
		}
	}
	defer release()

	b.mu.Lock()
	it := b.items[id]
	if already, err := replyWithdrawCheck(b, it, vis, itemVersion, version); already || err != nil {
		out := inboxReplyWithdrawal{version: version, already: already}
		if already {
			out.item = it.listed()
		}
		b.mu.Unlock()
		return out, err
	}
	g := currentSuggestion(it)
	now := time.Now().UTC()
	text, draftedAt, todoID := strings.TrimSpace(g.Text), g.At, ""
	if it.Agent != nil {
		todoID = it.Agent.TodoID
	}
	w := beginWrite(it)
	it.WithdrawnReplies = append(it.WithdrawnReplies, inboxWithdrawnReply{Version: g.Version, Text: text, SourceOf: suggestionReplyTarget(it), At: now})
	if n := len(it.WithdrawnReplies); n > inboxreconcile.WithdrawnRepliesKept {
		it.WithdrawnReplies = append([]inboxWithdrawnReply(nil), it.WithdrawnReplies[n-inboxreconcile.WithdrawnRepliesKept:]...)
	}
	if g.OnDemand {
		rememberRejectedReplyDraft(it, g.Text)
	}
	// The version is spent: the next suggestion never reuses it, an old draft's (version 1) included.
	it.SuggestSeq = max(it.SuggestSeq, g.Version)
	it.Suggestion, it.ReplyInstruction = nil, nil
	hideReplyDraft(it)
	if it.Agent != nil && it.Agent.AutoAgentNotify != nil && it.Agent.AutoAgentNotify.AgentStopped {
		it.Agent.AutoAgentNotify = nil
	}
	entry := InboxChainEntry{Kind: ChainWithdrawn, At: now, Via: ViaUser,
		Text: i18n.T(b.userLang(), "assistant-inbox_chain.withdrawn"), Detail: clip(text, 600)}
	if by.SessionID != "" {
		entry.Link = &InboxChainLink{Type: LinkSession, MachineID: by.MachineID, SessionID: by.SessionID}
	}
	b.chainAdd(it, entry)
	b.settle(w)
	b.mu.Unlock()

	if s.saveWrites(ctx, []*inboxWrite{w}, "its reply draft withdrawal")[id] {
		// Undone while it still held the change (saveWrites): the draft is back as it was, and a restart agrees.
		return inboxReplyWithdrawal{}, errInboxNotPersisted
	}
	// "Send" on a card takes the card's lock and then this lease; retiring the cards takes the card's lock, so the
	// lease goes first. A send that was waiting for it now finds the draft gone and is refused.
	release()
	out := inboxReplyWithdrawal{version: version}
	out.cards = s.retireWithdrawnReplyCards(ctx, id, todoID, draftedAt, now)
	b.mu.Lock()
	out.item = it.listed()
	b.mu.Unlock()
	s.workEvent("", by.SessionID, inboxReplyWithdrawnEvent, map[string]any{
		"item": id, "version": version, "conversation": by.SessionID, "cards": out.cards,
	})
	s.logf("inbox %s: reply draft v%d withdrawn on the owner's instruction in %s (%d cards retired)", id, version, short(by.SessionID), out.cards)
	return out, nil
}

// withdrawnReplySendRefused refuses a send that would bring a withdrawn draft back: a message card of the item while
// no newer reply draft stands, or the withdrawn words themselves posted as a direct reply, which is what an old app's
// send button does with the copy it still shows (inboxreconcile.WithdrawnReplySendRefused). A confirmed suggestion's
// own send is fenced by its version and attempt instead. replyInboxDoFull calls it holding the item's send lease,
// which a withdrawal holds too, so the answer cannot change under the send.
func (s *Service) withdrawnReplySendRefused(ctx context.Context, id, text string, fromCard, followDirect bool) error {
	if suggestionSendOnly(ctx) || !fromCard && !followDirect {
		return nil
	}
	b := &s.inbox
	b.mu.Lock()
	defer b.mu.Unlock()
	it := b.items[id]
	if it == nil || len(it.WithdrawnReplies) == 0 {
		return nil
	}
	draft := pendingReplyDraft(it)
	text = strings.TrimSpace(text)
	if inboxreconcile.WithdrawnReplySendRefused(withdrawnRecords(it), fromCard, draft != nil, draft != nil && strings.TrimSpace(draft.Text) == text,
		text, suggestionReplyTarget(it), time.Now()) {
		return errReplyDraftWithdrawn
	}
	return nil
}

// withdrawnReplyRedraftRefused refuses the processing conversation's own new reply draft for the source position a
// withdrawn draft answered. It does not apply to a conversation the item was handed to (from), to a handback, or once
// the owner asked again after the withdrawal: an instruction or "try again" (both recorded as instructed). Under b.mu.
func withdrawnReplyRedraftRefused(it *InboxItem, kind string, handback bool, from *SessionRef) error {
	if kind != SuggestReply || handback || from != nil || it.ReplyInstruction != nil || len(it.WithdrawnReplies) == 0 {
		return nil
	}
	var instructed []time.Time
	for _, e := range it.Chain {
		if e.Kind == ChainInstructed {
			instructed = append(instructed, e.At)
		}
	}
	if inboxreconcile.WithdrawnReplyRedraftRefused(withdrawnRecords(it), suggestionReplyTarget(it), instructed) {
		return errReplyRedraftWithdrawn
	}
	return nil
}

// retireWithdrawnReplyCards takes the unsent message cards about the item out of the conversation they were put in
// (the linked task's origin) and returns how many it retired. One the owner had only discarded, which leaves the
// item's draft standing, is retired the same way. Sending from a card it could not reach is still refused
// (withdrawnReplySendRefused); this only stops the cards from showing words that can no longer be sent.
func (s *Service) retireWithdrawnReplyCards(ctx context.Context, itemID, todoID string, draftedAt, now time.Time) int {
	if todoID == "" {
		return 0
	}
	t, ok, err := s.todo(ctx, todoID)
	if err != nil || !ok || t.Origin == "" {
		return 0
	}
	// A card is put in right after its draft; a page of the feed from just before the withdrawn draft holds it unless
	// the conversation has been very busy since.
	items, err := s.rawFeed(ctx, t.Origin, draftedAt.Add(-time.Minute))
	if err != nil {
		s.logf("inbox %s: read the cards of its withdrawn reply draft: %v", itemID, err)
		return 0
	}
	retired := 0
	for _, listed := range items {
		// A card put in after the withdrawal belongs to a draft made since.
		if listed.Kind == feedMessage && listed.Ref == itemID && !listed.At.After(now) && s.retireWithdrawnReplyCard(ctx, listed.ID, itemID, now) {
			retired++
		}
	}
	return retired
}

// cardWithdrawnAt is when a message card was retired because its draft was withdrawn, nil for a card that was not.
func cardWithdrawnAt(it FeedItem) *time.Time {
	var b struct {
		At *time.Time `json:"withdrawn_at"`
	}
	_ = json.Unmarshal(it.Body, &b)
	return b.At
}

// retireWithdrawnReplyCard retires one card under the lock its "Send" holds, reading it again there, and tells the
// apps. A card that copies the reply draft pending on the item by now is left alone: it is a newer draft's. The
// discard of a card the owner had already discarded can be undone from the app; the withdrawal cannot (decideDraft).
func (s *Service) retireWithdrawnReplyCard(ctx context.Context, cardID, itemID string, now time.Time) bool {
	s.inbox.cardSends.acquire(cardID)
	defer s.inbox.cardSends.release(cardID)
	card, err := s.feedItem(ctx, cardID)
	if err != nil || card == nil || card.Kind != feedMessage || card.Ref != itemID || cardSentAt(*card) != nil || cardWithdrawnAt(*card) != nil {
		return false
	}
	standing := ""
	s.inbox.mu.Lock()
	if it := s.inbox.items[itemID]; it != nil {
		if g := pendingReplyDraft(it); g != nil {
			standing = g.Text
		}
	}
	s.inbox.mu.Unlock()
	at := now.UTC().Truncate(time.Microsecond)
	if changed := cardChangedAt(*card); changed != nil && !at.After(*changed) {
		at = changed.Add(time.Microsecond)
	}
	raw, ok, err := inboxreconcile.RetiredCardBody(card.Body, standing, "wdr_"+randomHex(8), at)
	if ok {
		if ok, err = s.applyStandaloneDraftBody(ctx, *card, raw, at); err == nil && ok {
			card.Body = raw
			s.broadcastFeedItem(ctx, card.Conversation, *card)
			return true
		}
	}
	if err != nil {
		s.logf("inbox %s: retire card %s of its withdrawn reply draft: %v", itemID, cardID, err)
	}
	return false
}

// inbox_reply_withdraw: the main conversation's way to withdraw one pending reply draft. The model asking is never
// the authorization. The server establishes three things itself:
//
//  1. The caller is the saved main conversation on the assistant's computer, not a side chat speaking for it and not
//     a reader of outside content.
//  2. The owner asked. Either the turn under way is the owner's own message as the hub vouched for it
//     (verifiedOwnerRequestTurn: no schedule, wake, relay, hand-over or injected text) and those words, with attached
//     context left out, are a plain instruction to withdraw this draft and nothing else
//     (inboxreconcile.OwnerNamedReplyWithdrawal); or the owner approves a card showing the item and the draft, which
//     nothing but the owner can answer. A verified owner turn alone is not enough: within one the model also reads
//     mail and chat text, and "withdraw that draft" written by someone else must not count.
//  3. The item and the draft are the versions named, checked when the call arrives and again under the item's locks
//     when the withdrawal runs.

// replyWithdrawSubject is the draft a call names: what the owner's words can point at it by (target, against every
// other open item's pending reply draft, others) and what a confirmation card shows of it.
type replyWithdrawSubject struct {
	target       inboxreconcile.ReplyWithdrawTarget
	others       []inboxreconcile.ReplyWithdrawTarget
	title, draft string
	already      bool // that version was withdrawn before
}

func replyWithdrawTargetOf(it *InboxItem, g *InboxSuggestion) inboxreconcile.ReplyWithdrawTarget {
	return inboxreconcile.NewReplyWithdrawTarget(it.ID, it.Title, it.Sender, it.Where, g.Text)
}

// replyWithdrawSubjectOf reads item id's pending reply draft at version and every other open item's pending reply
// draft. The error is the reason the named draft cannot be withdrawn.
func (s *Service) replyWithdrawSubjectOf(ctx context.Context, id, itemVersion string, version int) (replyWithdrawSubject, error) {
	vis, err := s.replyWithdrawVisibility(ctx)
	if err != nil {
		return replyWithdrawSubject{}, err
	}
	b := &s.inbox
	b.mu.Lock()
	defer b.mu.Unlock()
	it := b.items[id]
	if already, err := replyWithdrawCheck(b, it, vis, itemVersion, version); already || err != nil {
		return replyWithdrawSubject{already: already}, err
	}
	g := currentSuggestion(it)
	out := replyWithdrawSubject{target: replyWithdrawTargetOf(it, g), title: firstNonEmpty(it.Title, it.Where, it.Sender, id), draft: g.Text}
	for _, o := range b.items {
		if o == nil || o == it || !o.open() {
			continue
		}
		if g := pendingReplyDraft(o); g != nil {
			out.others = append(out.others, replyWithdrawTargetOf(o, g))
		}
	}
	return out, nil
}

// toolInboxReplyWithdraw withdraws one pending Inbox reply draft for the main conversation, on the owner's word.
func (s *Service) toolInboxReplyWithdraw(ctx context.Context, machine, self string, args json.RawMessage) (string, error) {
	id, itemVersion, version, err := inboxreconcile.ParseReplyWithdrawArgs(args)
	if err != nil {
		return "", err
	}
	if machine == "" || self == "" || ctx.Value(asideCallerKey{}) != nil || isOutwardReader(ctx) || !s.isMainOn(ctx, machine, self) {
		return "", inboxreconcile.ErrReplyWithdrawCaller
	}
	subject, err := s.replyWithdrawSubjectOf(ctx, id, itemVersion, version)
	if err != nil {
		return "", err
	}
	if subject.already {
		return inboxreconcile.ReplyWithdrawResult(id, version, true), nil
	}
	withdraw := func(ctx context.Context) (string, error) {
		out, err := s.withdrawInboxReply(ctx, id, itemVersion, version, SessionRef{MachineID: machine, SessionID: self})
		if err != nil {
			return "", err
		}
		return inboxreconcile.ReplyWithdrawResult(id, out.version, out.already), nil
	}
	if s.verifiedOwnerRequestTurn(ctx, machine, self) {
		if texts, ok := s.schedule().VerifiedOwnerTurnTexts(ctx, machine, self); ok && inboxreconcile.OwnerNamedReplyWithdrawal(texts, subject.target, subject.others) {
			return withdraw(ctx)
		}
	}
	// Not verifiable from the owner's own words: the owner says so on a card.
	now := time.Now().UTC()
	card := proto.Interaction{ID: "ix_" + randomHex(6), MachineID: machine, SessionID: self,
		Kind: proto.IxPermission, ToolName: inboxReplyWithdrawTool, SessionTitle: "Persona",
		Summary: i18n.T(s.lang(ctx), "assistant-inbox.reply_withdraw_card", i18n.Args{
			"title": clip(oneLine(subject.title), 60), "draft": clip(oneLine(subject.draft), 200)}),
		ToolInput:     inboxreconcile.ReplyWithdrawCardInput(id, itemVersion, version, subject.title, subject.draft),
		DecisionClass: proto.DecisionOutward, CreatedAt: now, ExpiresAt: now.Add(settingCardWait)}
	outcome, err := s.waitPreparedCard(ctx, card, approvalops.Operation{
		OwnerOnly:   true,
		Replacement: machine + "\x00" + self + "\x00" + inboxReplyWithdrawTool + "\x00" + id + "\x00" + fmt.Sprint(version),
		Denied:      inboxreconcile.ReplyWithdrawDenied,
		Unanswered:  inboxreconcile.ReplyWithdrawUnanswered,
		Apply: func(ctx context.Context, _ proto.Resolution) (string, error) {
			// The card named one item version and one draft version: after a change it is another proposal.
			text, err := withdraw(ctx)
			if inboxreconcile.ReplyWithdrawProposalStale(err) {
				return "", approvalops.ErrStale
			}
			return text, err
		},
	})
	return outcome.Text, err
}
