package turnread

import (
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

// SelectBriefInput finds the transcript item that started the work behind a task brief.
// It skips automatic continuations, then accepts an unqueued wake as their origin if
// no newer input started the work. It returns the index, source, and context-stripped
// owner text. The index is -1 when no item qualifies.
func SelectBriefInput(items []proto.Item, stripContext func(string) string) (int, *proto.MessageSource, string) {
	skippedContinuation := false
	for i := len(items) - 1; i >= 0; i-- {
		it := items[i]
		resumedWake := skippedContinuation && it.Wake && !it.Queued
		if !resumedWake && (it.Role != "user" || it.Kind != proto.KindText || it.Task != nil && !it.Wake) {
			continue // a tool result, a picture, a background task's notice inside the turn
		}
		source := prompts.ItemSource(it)
		if source != nil && source.Kind == proto.SourceAutoContinue && !it.Wake {
			skippedContinuation = true
			continue
		}
		if source == nil && it.From == "" && !it.Wake {
			words := stripContext(it.Text)
			if words == "" {
				continue // only context: not what led to anything
			}
			return i, nil, words
		}
		return i, source, ""
	}
	return -1, nil, ""
}

// BriefStanding says how far the owner's input SelectBriefInput chose can be held to as the request.
type BriefStanding int

const (
	// BriefPinned: the owner's input started its turn. Its words are the request.
	BriefPinned BriefStanding = iota
	// BriefUnpinned: the owner started the turn and wrote again while it ran. The work is theirs, but it cannot be
	// held to one of those messages.
	BriefUnpinned
	// BriefFollowed: the owner only wrote while a turn that another input started was running. The work follows that
	// input.
	BriefFollowed
	// BriefStartUnseen: the owner wrote while a turn was running, and items do not reach the turn's start.
	BriefStartUnseen
)

// OwnerBriefStanding judges the owner's input at index chosen, as SelectBriefInput returned it with words. An input
// queued while a turn was running did not start that turn. The turn's start is read again by SelectBriefInput's own
// rules from what came before, without the user text queued meanwhile: start is its index (-1 when items do not
// reach it) and source its source when it is not the owner's.
func OwnerBriefStanding(items []proto.Item, chosen int, stripContext func(string) string) (standing BriefStanding, start int, source *proto.MessageSource) {
	if chosen < 0 || chosen >= len(items) || !items[chosen].Queued {
		return BriefPinned, chosen, nil
	}
	before, at := make([]proto.Item, 0, chosen), make([]int, 0, chosen)
	for i, it := range items[:chosen] {
		if it.Queued && it.Role == "user" && it.Kind == proto.KindText {
			continue // written while a turn ran: it started none
		}
		before, at = append(before, it), append(at, i)
	}
	i, source, words := SelectBriefInput(before, stripContext)
	switch {
	case i < 0:
		return BriefStartUnseen, -1, nil
	case words != "":
		return BriefUnpinned, at[i], nil
	}
	return BriefFollowed, at[i], source
}
