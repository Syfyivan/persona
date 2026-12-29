package persona.core.domain.tasks

import java.time.Instant
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test
import persona.core.contracts.Interaction
import persona.core.contracts.Session
import persona.core.contracts.Todo
import persona.core.contracts.TodoAgent
import persona.core.contracts.generated.ConversationTray
import persona.core.contracts.generated.ConversationTrayEntries
import persona.core.contracts.generated.ConversationTrayEntry
import persona.core.contracts.generated.ConversationTrayEpoch
import persona.core.contracts.generated.ConversationTrayRow
import persona.core.contracts.generated.ConversationTrayRowKey
import persona.core.contracts.generated.TodoWait
import persona.core.contracts.generated.TodoWaitKind
import persona.core.contracts.generated.TodoWaitParty

/**
 * Waiting files and counts by whose move ends the wait (`wait.party`, docs/assistant/todos.md "Typed waiting reason"):
 * a wait the owner ends is a Needs you row, a recheck by the assistant and the idle steps that wait with it are listed
 * and never counted, and a wait that names no party, or one this app does not know, counts as it always did. Web:
 * `lib/parked-task-roots.ts` `parkedCount`; hub: `tray.go` `selfRecheck`.
 */
class ParkedWaitPartyTest {
    private val now = Instant.parse("2026-12-03T09:00:00Z").toEpochMilli()
    private val at = "2026-12-03T08:00:00Z"

    private fun wait(party: TodoWaitParty?, kind: TodoWaitKind = TodoWaitKind.ExternalEvent) =
        TodoWait(kind = kind, waitingOn = "the venue", since = at, party = party)

    private fun todo(id: String, wait: TodoWait? = null, partOf: String? = null) =
        Todo(id = id, title = id, origin = "main", wait = wait, partOf = partOf, createdAt = at, updatedAt = at)

    private fun entries(todos: List<Todo>, sessions: List<Session> = emptyList(), interactions: List<Interaction> = emptyList()) =
        assistantEntries(
            conversation = "main", main = "main", todos = todos, sessions = sessions, interactions = interactions,
            plans = emptyList(), feed = emptyList(), now = now,
        )

    private fun tray(vararg running: String) = ConversationTray(
        epoch = ConversationTrayEpoch("e1"),
        rev = 1,
        asOf = 1796000000000L,
        entries = ConversationTrayEntries(
            running = ConversationTrayEntry(n = running.size, rows = running.map { ConversationTrayRow(key = ConversationTrayRowKey(it)) }),
        ),
    )

    private val recheck = todo("t-recheck", wait(TodoWaitParty.Assistant, TodoWaitKind.Date))
    private val stepOne = todo("t-step-one", partOf = "t-recheck")
    private val stepTwo = todo("t-step-two", partOf = "t-recheck")

    @Test
    fun `a wait the owner ends is one Needs you row and never a Waiting one`() {
        val got = entries(listOf(todo("t-owner", wait(TodoWaitParty.Owner, TodoWaitKind.PersonReply))))

        assertEquals(listOf("task:t-owner"), got.needsYou.map { it.key })
        assertTrue(got.parked.isEmpty())
        assertTrue(got.running.isEmpty())
        assertEquals(0, got.parkedCount)
        assertFalse(got.showsParkedEntry(expanded = false))
    }

    @Test
    fun `a card from an Agent on a task that waits on the owner still comes first, once`() {
        val session = Session(machineId = "box", sessionId = "tests", title = "Venue", cwd = "/w",
            state = "needs_you", status = "blocked", updatedAt = at)
        val card = Interaction("perm", machineId = "box", sessionId = "tests", kind = "permission", toolName = "Bash", createdAt = at)
        val asking = todo("t-card", wait(TodoWaitParty.Owner, TodoWaitKind.PersonReply))
            .copy(agents = listOf(TodoAgent("box", "tests", linkedAt = at)))
        val got = entries(listOf(asking), listOf(session), listOf(card))

        assertEquals(listOf("task:t-card"), got.needsYou.map { it.key })
        assertEquals(1, (got.needsYou.single() as NeedsYouEntry.Task).asks.size)
        assertTrue(got.parked.isEmpty())
    }

    @Test
    fun `a finished or cancelled task with a wait on the owner asks nothing`() {
        val owner = todo("t-owner", wait(TodoWaitParty.Owner, TodoWaitKind.PersonReply))
        for (closed in listOf(owner.copy(doneAt = at), owner.copy(cancelledAt = at))) {
            val got = entries(listOf(closed))
            assertTrue(got.needsYou.isEmpty())
            assertTrue(got.parked.isEmpty())
            assertEquals(0, got.parkedCount)
        }
    }

    @Test
    fun `a recheck by the assistant and the idle steps that wait with it are listed and not counted`() {
        val todos = listOf(recheck, stepOne, stepTwo)
        val got = entries(todos)

        assertEquals(setOf("task:t-recheck", "task:t-step-one", "task:t-step-two"), got.parked.map { it.key }.toSet())
        assertTrue(got.needsYou.isEmpty())
        assertEquals(0, got.parkedCount)
        // the entry stays reachable though its number is zero
        assertTrue(got.showsParkedEntry(expanded = false))
        assertEquals(listOf("t-recheck"), groupParkedTasks(got.parked, todos, now).map { it.item.todo.id })
    }

    @Test
    fun `steps with a wait of their own under a recheck count their visible root once`() {
        val todos = listOf(
            recheck, stepOne,
            todo("t-event", wait(TodoWaitParty.Event), partOf = "t-recheck"),
            todo("t-person", wait(TodoWaitParty.SomeoneElse, TodoWaitKind.PersonReply), partOf = "t-recheck"),
        )
        val got = entries(todos)

        assertEquals(4, got.parked.size)
        assertEquals(1, got.parkedCount)
        assertEquals(1, groupParkedTasks(got.parked, todos, now).size)
    }

    @Test
    fun `a wait that names no party or an unknown one counts as it always did`() {
        val todos = listOf(
            todo("t-legacy", wait(null, TodoWaitKind.Parked)),
            todo("t-legacy-step", partOf = "t-legacy"),
            todo("t-newer", wait(TodoWaitParty.Unknown("committee"))),
        )
        val got = entries(todos)

        assertEquals(3, got.parked.size)
        assertTrue(got.needsYou.isEmpty())
        assertEquals(2, got.parkedCount)
    }

    @Test
    fun `a mixed tree counts what waits on other people and events only`() {
        val todos = listOf(
            recheck, stepOne,
            todo("t-event", wait(TodoWaitParty.Event)),
            todo("t-event-step", partOf = "t-event"),
            todo("t-person", wait(TodoWaitParty.SomeoneElse, TodoWaitKind.PersonReply)),
            todo("t-recheck-alone", wait(TodoWaitParty.Assistant, TodoWaitKind.Date)),
            todo("t-legacy", wait(null, TodoWaitKind.Parked)),
            todo("t-owner", wait(TodoWaitParty.Owner, TodoWaitKind.PersonReply)),
        )
        val got = entries(todos)

        assertEquals(listOf("task:t-owner"), got.needsYou.map { it.key })
        assertEquals(7, got.parked.size)
        assertFalse("task:t-owner" in got.parked.map { it.key })
        // t-event, t-person and t-legacy; the two rechecks and their step are listed only
        assertEquals(3, got.parkedCount)
        assertEquals(got.parkedCount, parkedCount(got.parked, todos))
    }

    @Test
    fun `an empty list has no number and no entry until its tray is open`() {
        val got = entries(emptyList())

        assertEquals(0, parkedCount(emptyList()))
        assertTrue(got.parked.isEmpty())
        assertEquals(0, got.parkedCount)
        assertFalse(got.showsParkedEntry(expanded = false))
        assertTrue(got.showsParkedEntry(expanded = true))
    }

    @Test
    fun `rows the hub takes into In progress leave the rest counted by the same rule`() {
        val todos = listOf(
            recheck,
            todo("t-event-a", wait(TodoWaitParty.Event)),
            todo("t-event-b", wait(TodoWaitParty.Event)),
        )
        val own = entries(todos)
        assertEquals(2, own.parkedCount)

        // nothing taken: the count is the one already there
        val untouched = withTrayRunning(own, tray(), todos).entries
        assertEquals(3, untouched.parked.size)
        assertEquals(2, untouched.parkedCount)

        val one = withTrayRunning(own, tray("task:t-event-a"), todos).entries
        assertEquals(setOf("task:t-recheck", "task:t-event-b"), one.parked.map { it.key }.toSet())
        assertEquals(1, one.parkedCount)

        // only the recheck is left: listed, not counted, and its entry still opens
        val both = withTrayRunning(own, tray("task:t-event-a", "task:t-event-b"), todos).entries
        assertEquals(listOf("task:t-recheck"), both.parked.map { it.key })
        assertEquals(0, both.parkedCount)
        assertTrue(both.showsParkedEntry(expanded = false))

        val recheckTaken = withTrayRunning(own, tray("task:t-recheck"), todos).entries
        assertEquals(setOf("task:t-event-a", "task:t-event-b"), recheckTaken.parked.map { it.key }.toSet())
        assertEquals(2, recheckTaken.parkedCount)
    }
}
