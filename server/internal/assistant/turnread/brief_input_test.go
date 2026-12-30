package turnread_test

import (
	"testing"

	"github.com/nwverse/persona/server/internal/assistant/channelpace"
	"github.com/nwverse/persona/server/internal/assistant/turnread"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestSelectBriefInput(t *testing.T) {
	owner := proto.Item{Role: "user", Kind: proto.KindText, Text: "What is on my calendar today?"}
	reply := proto.Item{Role: "assistant", Kind: proto.KindText, Text: "Two meetings."}
	wake := proto.Item{Role: "system", Kind: proto.KindNotice, Wake: true, Text: "Background task update"}
	queuedWake := wake
	queuedWake.Queued = true
	continuation := proto.Item{Role: "user", Kind: proto.KindText,
		Text: prompts.MessageSourceText("Choose a compliant alternative.", &proto.MessageSource{Kind: proto.SourceAutoContinue})}
	claudeWake := proto.Item{Role: "user", Kind: proto.KindToolResult, Task: &proto.TaskNote{Status: "completed"}, Wake: true}
	taskNotice := proto.Item{Role: "system", Kind: proto.KindNotice, Task: &proto.TaskNote{Status: "completed"}}
	textWake := proto.Item{Role: "user", Kind: proto.KindText, Wake: true}
	patrol := proto.Item{Role: "user", Kind: proto.KindText, Text: "Run the check.", Source: &proto.MessageSource{Kind: proto.SourcePatrol}}
	relay := proto.Item{Role: "user", Kind: proto.KindText, Text: "From a leader.", Source: &proto.MessageSource{Kind: proto.SourceConversation}}
	contextOnly := proto.Item{Role: "user", Kind: proto.KindText, Text: "<persona-context>snapshot</persona-context>"}

	for _, tc := range []struct {
		name  string
		items []proto.Item
		index int
		kind  string
		words string
	}{
		{"routine", []proto.Item{owner, patrol}, 1, proto.SourcePatrol, ""},
		{"relay", []proto.Item{owner, relay}, 1, proto.SourceConversation, ""},
		{"empty history", nil, -1, "", ""},
		{"autonomous wake followed by policy continuation", []proto.Item{owner, reply, wake, continuation}, 2, "", ""},
		{"Claude task wake without a continuation", []proto.Item{owner, reply, claudeWake}, 0, "", owner.Text},
		{"Claude task wake followed by policy continuation", []proto.Item{owner, reply, claudeWake, continuation}, 2, "", ""},
		{"system notice wake without a continuation", []proto.Item{owner, reply, wake}, 0, "", owner.Text},
		{"policy continuation without a wake", []proto.Item{owner, continuation}, 0, "", owner.Text},
		{"user text wake", []proto.Item{owner, reply, textWake}, 2, "", ""},
		{"owner message after an earlier wake", []proto.Item{wake, owner, continuation}, 1, "", owner.Text},
		{"queued wake in owner turn", []proto.Item{owner, queuedWake, continuation}, 0, "", owner.Text},
		{"finished task notice", []proto.Item{owner, taskNotice}, 0, "", owner.Text},
		{"owner message", []proto.Item{owner}, 0, "", owner.Text},
		{"context only after owner message", []proto.Item{owner, contextOnly}, 0, "", owner.Text},
	} {
		t.Run(tc.name, func(t *testing.T) {
			index, source, words := turnread.SelectBriefInput(tc.items, channelpace.ClipContext)
			kind := ""
			if source != nil {
				kind = source.Kind
			}
			if index != tc.index || kind != tc.kind || words != tc.words {
				t.Fatalf("input = (%d, %q, %q), want (%d, %q, %q)", index, kind, words, tc.index, tc.kind, tc.words)
			}
		})
	}
}

func TestOwnerBriefStanding(t *testing.T) {
	owner := proto.Item{Role: "user", Kind: proto.KindText, Text: "Book the trip."}
	queued := proto.Item{Role: "user", Kind: proto.KindText, Text: "Also check the visa rules.", Queued: true}
	earlierQueued := proto.Item{Role: "user", Kind: proto.KindText, Text: "And the hotel.", Queued: true}
	reply := proto.Item{Role: "assistant", Kind: proto.KindText, Text: "On it."}
	wake := proto.Item{Role: "system", Kind: proto.KindNotice, Wake: true, Text: "Background task update"}
	continuation := proto.Item{Role: "user", Kind: proto.KindText,
		Text: prompts.MessageSourceText("Choose a compliant alternative.", &proto.MessageSource{Kind: proto.SourceAutoContinue})}
	textWake := proto.Item{Role: "user", Kind: proto.KindText, Wake: true}
	patrol := proto.Item{Role: "user", Kind: proto.KindText, Text: "Run the check.", Source: &proto.MessageSource{Kind: proto.SourcePatrol}}
	relay := proto.Item{Role: "user", Kind: proto.KindText, Text: "From a leader.", Source: &proto.MessageSource{Kind: proto.SourceConversation}}

	for _, tc := range []struct {
		name     string
		items    []proto.Item
		standing turnread.BriefStanding
		start    int
		kind     string
	}{
		{"the owner's message started its turn", []proto.Item{owner, reply}, turnread.BriefPinned, 0, ""},
		{"a later message that started its own turn", []proto.Item{owner, reply, owner}, turnread.BriefPinned, 2, ""},
		{"written again while their own turn ran", []proto.Item{owner, reply, queued}, turnread.BriefUnpinned, 0, ""},
		{"written twice while their own turn ran", []proto.Item{owner, earlierQueued, reply, queued}, turnread.BriefUnpinned, 0, ""},
		{"written while a routine's run was going", []proto.Item{owner, reply, patrol, queued}, turnread.BriefFollowed, 2, proto.SourcePatrol},
		{"written while a relayed message was handled", []proto.Item{relay, earlierQueued, queued}, turnread.BriefFollowed, 0, proto.SourceConversation},
		{"written while a user-text wake was handled", []proto.Item{owner, reply, textWake, queued}, turnread.BriefFollowed, 2, ""},
		{"written while a continued wake was handled", []proto.Item{owner, reply, wake, continuation, queued}, turnread.BriefFollowed, 2, ""},
		{"written after a notice wake resumed their turn", []proto.Item{owner, reply, wake, queued}, turnread.BriefUnpinned, 0, ""},
		{"the turn's start is outside the page", []proto.Item{reply, earlierQueued, queued}, turnread.BriefStartUnseen, -1, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chosen, _, words := turnread.SelectBriefInput(tc.items, channelpace.ClipContext)
			if words == "" {
				t.Fatalf("selected (%d, %q), want an owner's message with words", chosen, words)
			}
			standing, start, source := turnread.OwnerBriefStanding(tc.items, chosen, channelpace.ClipContext)
			kind := ""
			if source != nil {
				kind = source.Kind
			}
			if standing != tc.standing || start != tc.start || kind != tc.kind {
				t.Fatalf("standing = (%d, %d, %q), want (%d, %d, %q)", standing, start, kind, tc.standing, tc.start, tc.kind)
			}
			if tc.standing == turnread.BriefFollowed && source == nil && !tc.items[start].Wake {
				t.Fatalf("followed input %d has neither a source nor a wake", start)
			}
		})
	}
}

func TestSelectBriefInputOwnerContext(t *testing.T) {
	for input, want := range map[string]string{
		"<persona-context kind=\"context\" title=\"x\" url=\"\">\nSnapshot\n</persona-context>\nThe owner’s question":                               "The owner’s question",
		"<persona-context>\nSnapshot\n</persona-context>\n<persona-context kind=\"doc\">Document</persona-context>\nQuestion":                       "Question",
		"Question\n<persona-context kind=\"context\">\nClipped":                                                                                     "Question",
		"<persona-context kind=\"quote\" title=\"Persona\">\nContains <persona-context> literally\n</persona-context>\n\nFix it":                    "Fix it",
		"<persona-context kind=\"quote\" title=\"Persona\">\nContains <persona-context>x</persona-context>\n</persona-context>\n\nFix it":           "Fix it",
		"<persona-context kind=\"quote\" title=\"Persona\">\nContains &lt;persona-context> and &lt;/persona-context>\n</persona-context>\n\nFix it": "Fix it",
		"Explain the <persona-context> tag":    "Explain the <persona-context> tag",
		"<persona-context> is an unclosed tag": "<persona-context> is an unclosed tag",
	} {
		item := proto.Item{Role: "user", Kind: proto.KindText, Text: input}
		index, source, words := turnread.SelectBriefInput([]proto.Item{item}, channelpace.ClipContext)
		if index != 0 || source != nil || words != want {
			t.Errorf("input for %q = (%d, %+v, %q), want owner text %q", input, index, source, words, want)
		}
	}
}
