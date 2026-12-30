package prompts

import (
	"strings"
	"testing"
)

// An owner's answer handed to the supervisor is told as that, with the handoff's detail, and not as a worker that
// stopped unfinished. The stop is added only when a later turn was judged not done, never for one that only waits;
// a stopped turn and every other handoff read as before.
func TestSuperviseHandoversAreNotToldAsUnfinishedStops(t *testing.T) {
	const detail = "ship option B (no Agent could take it)"
	for _, renderer := range []struct {
		name, stopped, undelivered, findingDrop string
		render                                  func([]SuperviseEntry) string
	}{
		{
			"assistant", "Agent 停下了，但没做完", // i18n-ignore: the digest's rendered wording
			"The owner's decision is recorded but did not reach the Agent: pass it on",
			"The owner chose what to do with an investigation finding; it is recorded for you to take over and was not sent to the Agent",
			func(e []SuperviseEntry) string { return RenderSupervise(Supervise{Entries: e}) },
		},
		{
			"worker", "the worker stopped, but the work is not finished",
			"the owner's decision is recorded but did not reach the worker and still has to be passed on",
			"the owner chose what to do with an investigation finding; it is recorded for you to take over and was not sent to the worker",
			RenderWorkerSupervise,
		},
	} {
		for _, tc := range []struct {
			name     string
			handover string // SuperviseEntry.Handover
			later    bool   // SuperviseEntry.StoppedUnfinished
			want     string // the handover sentence expected, "" for none
			stopped  bool   // whether the unfinished-stop sentence is expected
		}{
			{"stopped turn", "", false, "", true},
			{"another handoff", "", true, "", true},
			{"unknown cause", "something_newer", false, "", true},
			{"undelivered decision", "undelivered_decision", false, renderer.undelivered, false},
			{"undelivered decision, then a turn that only waits", "undelivered_decision", false, renderer.undelivered, false},
			{"undelivered decision, then a turn judged not done", "undelivered_decision", true, renderer.undelivered, true},
			{"finding drop", "finding_drop", false, renderer.findingDrop, false},
			{"finding drop, then a turn judged not done", "finding_drop", true, renderer.findingDrop, true},
		} {
			t.Run(renderer.name+"/"+tc.name, func(t *testing.T) {
				out := renderer.render([]SuperviseEntry{{
					ID: "todo_1", Title: "Deploy", Kind: "idle", Detail: detail,
					Handover: tc.handover, StoppedUnfinished: tc.later,
				}})
				if got := strings.Count(out, renderer.stopped); got != map[bool]int{true: 1}[tc.stopped] {
					t.Errorf("unfinished-stop sentence told %d time(s), want stopped=%v:\n%s", got, tc.stopped, out)
				}
				for _, sentence := range []string{renderer.undelivered, renderer.findingDrop} {
					if got := strings.Count(out, sentence); got != map[bool]int{true: 1}[sentence == tc.want] {
						t.Errorf("%q told %d time(s), want %q:\n%s", sentence, got, tc.want, out)
					}
				}
				if !strings.Contains(out, detail) {
					t.Errorf("the handoff's detail is gone:\n%s", out)
				}
				if tc.want != "" && tc.stopped && strings.Index(out, renderer.stopped) > strings.Index(out, tc.want) {
					t.Errorf("the stop is not told before the handover:\n%s", out)
				}
			})
		}
	}
}
