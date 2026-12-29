import Foundation
import Testing
@testable import Persona
import PersonaWire

/// Plan-start overlap notices (`code: "plan_overlap"`) and parent to-do active `part_of` subtask rollup (#19136).
@Suite(.serialized)
@MainActor
struct PlanOverlapAndSubtaskRollupTests {
    private func decode<T: Decodable>(_ json: String, as: T.Type) throws -> T {
        try JSON.decoder.decode(T.self, from: Data(json.utf8))
    }

    private func makePlan(id: String = "plan_1", conversation: String = "conv_1") -> TaskPlan {
        TaskPlan(
            id: id,
            conversation: conversation,
            tasks: [PlanTask(title: "Fix login timeout", prompt: "Fix timeout", machine: "box", cwd: "/code/app")],
            state: .open
        )
    }

    private func makeSession(
        machine: String = "m1",
        id: String,
        state: AgentState,
        waits: Bool = false
    ) throws -> Session {
        let work = waits ? #","work":{"phase":"blocked","on":"external","wait":"CI"}"# : ""
        let json = #"{"machine_id":"\#(machine)","session_id":"\#(id)","title":"\#(id)","cwd":"/tmp","status":"\#(state == .working ? "working" : "idle")","state":"\#(state.rawValue)"\#(work)}"#
        return try decode(json, as: Session.self)
    }

    private func makeTodoStore(
        todos: [TodoItem] = [],
        read: @escaping TodoStore.Read = { try await $0.todos(etag: $1) }
    ) -> TodoStore {
        TodoStore(
            cachedTodos: todos,
            cacheWriter: nil,
            hubListChanged: {},
            read: read,
            v1: TodoStore.V1(
                isOn: { false },
                features: { TodoFeatures() },
                lookup: { _ in nil },
                loadCache: { nil },
                saveCache: nil
            )
        )
    }

    private func makeOverlapAPIError(
        message: String,
        todoID: String? = nil,
        todoTitle: String? = nil,
        todoURL: String? = nil
    ) -> APIError {
        var payload: [String: Any] = [
            "error": message,
            "code": "plan_overlap",
            "retryable": false,
        ]
        if let todoID { payload["todo_id"] = todoID }
        if let todoTitle { payload["todo_title"] = todoTitle }
        if let todoURL { payload["todo_url"] = todoURL }
        let data = try! JSONSerialization.data(withJSONObject: payload)
        return APIError(
            status: 409,
            message: APIError.message(in: data) ?? message,
            fields: APIError.fields(in: data)
        )
    }

    // MARK: - Plan overlap

    @Test func planOverlapParsesFieldsAndURLVariants() throws {
        let err = makeOverlapAPIError(
            message: "这项工作已经由「修复登录超时」在做。",
            todoID: "todo_existing",
            todoTitle: "修复登录超时",
            todoURL: "/todos/todo_existing"
        )
        let notice = try #require(PlanOverlapNotice(error: err))
        #expect(notice.message == "这项工作已经由「修复登录超时」在做。")
        #expect(notice.todoID == "todo_existing")
        #expect(notice.todoTitle == "修复登录超时")
        #expect(notice.hasTarget)
        #expect(!notice.message.contains("todo_"))
        #expect(!notice.message.contains("agent_send"))
        #expect(!notice.message.contains("continues"))
        #expect(!notice.message.contains("distinct_from"))

        #expect(PlanOverlapNotice.parseTarget(todoID: nil, rawURL: "/todos/todo_rel").todoID == "todo_rel")
        #expect(PlanOverlapNotice.parseTarget(todoID: nil, rawURL: "/todos?id=todo_q").todoID == "todo_q")
        #expect(PlanOverlapNotice.parseTarget(todoID: nil, rawURL: "https://hub.example/todos/todo_web").todoID == "todo_web")
        #expect(PlanOverlapNotice.parseTarget(todoID: nil, rawURL: "https://hub.example/prefix/todos/todo_sub").todoID == "todo_sub")
        #expect(PlanOverlapNotice.parseTarget(todoID: nil, rawURL: "persona://open/todos/todo_app").todoID == "todo_app")
        #expect(PlanOverlapNotice.parseTarget(todoID: nil, rawURL: "persona://task/todo_legacy").todoID == "todo_legacy")

        let customURL = PlanOverlapNotice.parseTarget(todoID: nil, rawURL: "https://hub.example/custom/view")
        #expect(customURL.todoID == nil)
        #expect(customURL.url?.absoluteString == "https://hub.example/custom/view")

        let unsafe = PlanOverlapNotice.parseTarget(todoID: nil, rawURL: "javascript:alert(1)")
        #expect(unsafe.todoID == nil && unsafe.url == nil)

        let otherErr = APIError(status: 400, message: "bad request", fields: ["code": "invalid_request"])
        #expect(PlanOverlapNotice(error: otherErr) == nil)
    }

    @Test func startPlanOverlapShowsLocalizedMessageAndOpensExistingTodo() async throws {
        let hub = FakeHub()
        let plan = makePlan(id: "plan_overlap_1")
        hub.on("POST", "/api/v1/task-plans/\(plan.id)/start") { _ in
            throw self.makeOverlapAPIError(
                message: "这项工作已经由「修复登录超时」在做。",
                todoID: "todo_existing",
                todoTitle: "修复登录超时",
                todoURL: "/todos/todo_existing"
            )
        }
        var toasts: [Toast] = []
        var openedTodos: [String] = []
        let todoStore = makeTodoStore()
        let store = TasksStore(
            todoStore: todoStore,
            toast: { toasts.append($0) },
            openTodo: { openedTodos.append($0) }
        )

        await store.start(plan, api: hub.client)

        let toast = try #require(toasts.last)
        #expect(toast.style == .error)
        #expect(toast.message == "这项工作已经由「修复登录超时」在做。")
        #expect(!toast.message.hasPrefix("没开起来"))
        #expect(toast.action?.title == "打开任务")
        #expect(store.planOverlaps[plan.id]?.todoID == "todo_existing")

        toast.action?.run()
        #expect(openedTodos == ["todo_existing"])
    }

    @Test func startPlanOverlapFallsBackToTodoURLWhenTodoIDIsAbsent() async throws {
        let hub = FakeHub()
        let planFromPath = makePlan(id: "plan_url_path")
        let planFromHTTP = makePlan(id: "plan_url_http")
        let planNoTarget = makePlan(id: "plan_no_target")

        hub.on("POST", "/api/v1/task-plans/\(planFromPath.id)/start") { _ in
            throw self.makeOverlapAPIError(
                message: "这项工作已经由「日志清理」在做。",
                todoURL: "/todos/todo_from_path"
            )
        }
        hub.on("POST", "/api/v1/task-plans/\(planFromHTTP.id)/start") { _ in
            throw self.makeOverlapAPIError(
                message: "这项工作已经在做了。",
                todoURL: "https://hub.example/work/item-42"
            )
        }
        hub.on("POST", "/api/v1/task-plans/\(planNoTarget.id)/start") { _ in
            throw self.makeOverlapAPIError(message: "这项工作已经在做了。")
        }

        var toasts: [Toast] = []
        var openedTodos: [String] = []
        var openedURLs: [URL] = []
        let todoStore = makeTodoStore()
        let store = TasksStore(
            todoStore: todoStore,
            toast: { toasts.append($0) },
            openTodo: { openedTodos.append($0) },
            openURL: { openedURLs.append($0) }
        )

        await store.start(planFromPath, api: hub.client)
        toasts.last?.action?.run()
        #expect(openedTodos == ["todo_from_path"])

        await store.start(planFromHTTP, api: hub.client)
        toasts.last?.action?.run()
        #expect(openedURLs.map(\.absoluteString) == ["https://hub.example/work/item-42"])

        await store.start(planNoTarget, api: hub.client)
        #expect(toasts.last?.message == "这项工作已经在做了。")
        #expect(toasts.last?.action == nil)
    }

    @Test func startPlanNonOverlapErrorKeepsExistingPrefixAndSuccessfulStartClearsOverlap() async throws {
        let hub = FakeHub()
        let plan = makePlan(id: "plan_other")
        hub.on("POST", "/api/v1/task-plans/\(plan.id)/start") { _ in
            throw APIError(status: 400, message: "工作目录不存在", fields: ["code": "invalid_request"])
        }
        var toasts: [Toast] = []
        let todoStore = makeTodoStore()
        let store = TasksStore(todoStore: todoStore, toast: { toasts.append($0) })

        await store.start(plan, api: hub.client)

        let toast = try #require(toasts.last)
        #expect(toast.message == "没开起来：工作目录不存在")
        #expect(toast.action == nil)
        #expect(store.planOverlaps[plan.id] == nil)

        // An overlap notice recorded on a plan clears once the plan starts cleanly.
        hub.on("POST", "/api/v1/task-plans/\(plan.id)/start") { _ in
            throw self.makeOverlapAPIError(message: "这项工作已经由「A」在做。", todoID: "todo_a")
        }
        await store.start(plan, api: hub.client)
        #expect(store.planOverlaps[plan.id]?.todoID == "todo_a")

        hub.on("POST", "/api/v1/task-plans/\(plan.id)/start", json: #"{"plan":{"id":"plan_other","conversation":"conv_1","state":"started","tasks":[{"title":"Fix login timeout","prompt":"Fix timeout","machine":"box","cwd":"/code/app"}]}}"#)
        hub.on("GET", "/api/v1/todos", json: #"{"todos":[]}"#)
        await store.start(plan, api: hub.client)
        #expect(store.planOverlaps[plan.id] == nil)
    }

    // MARK: - Parent to-do active subtask rollup

    @Test func todoSummaryActiveStepViewMatchesWorkingAndWaitingOnly() {
        let working = TodoSummary(phase: .working, section: .working, reason: .agentRunning, steps: TodoStepCount(done: 0, total: 2))
        let waiting = TodoSummary(phase: .waiting, section: .waiting, reason: .parked, steps: TodoStepCount(done: 1, total: 3))
        let noSteps = TodoSummary(phase: .working, section: .working, reason: .agentRunning, steps: nil)
        let zeroSteps = TodoSummary(phase: .working, section: .working, reason: .agentRunning, steps: TodoStepCount(done: 0, total: 0))
        let idleSteps = TodoSummary(phase: .todo, section: .todo, reason: .rest, steps: TodoStepCount(done: 0, total: 2))
        let needsYouSteps = TodoSummary(phase: .needsYou, section: .needsYou, reason: .ownerDecides, steps: TodoStepCount(done: 0, total: 2))

        #expect(working.activeStepTaskState == .working && working.hasActiveStepView)
        #expect(waiting.activeStepTaskState == .waiting && waiting.hasActiveStepView)
        #expect(noSteps.activeStepTaskState == nil && !noSteps.hasActiveStepView)
        #expect(zeroSteps.activeStepTaskState == nil && !zeroSteps.hasActiveStepView)
        #expect(idleSteps.activeStepTaskState == nil && !idleSteps.hasActiveStepView)
        #expect(needsYouSteps.activeStepTaskState == nil && !needsYouSteps.hasActiveStepView)
    }

    @Test func tasksStoreStateRollsUpActiveStepViewAndPartOfSubtasks() async throws {
        let workingSession = try makeSession(id: "s_work", state: .working)
        let waitingSession = try makeSession(id: "s_wait", state: .idle, waits: true)
        let idleSession = try makeSession(id: "s_idle", state: .idle)
        let sessionsByID = ["s_work": workingSession, "s_wait": waitingSession, "s_idle": idleSession]

        let parentWorking = TodoItem(id: "parent_work", title: "总待办（子任务在跑）")
        let childWorking = TodoItem(
            id: "child_work",
            title: "实现接口",
            agents: [TodoItem.Agent(machineID: "m1", sessionID: "s_work")],
            partOf: "parent_work"
        )
        let parentWaiting = TodoItem(id: "parent_wait", title: "总待办（子任务在等）")
        let childWaiting = TodoItem(
            id: "child_wait",
            title: "等待 CI",
            agents: [TodoItem.Agent(machineID: "m1", sessionID: "s_wait")],
            partOf: "parent_wait"
        )
        let parentIdle = TodoItem(id: "parent_idle", title: "总待办（子任务已停/完成）")
        let childDone = TodoItem(
            id: "child_done",
            title: "已完成子任务",
            doneAt: .now,
            agents: [TodoItem.Agent(machineID: "m1", sessionID: "s_work")],
            partOf: "parent_idle"
        )
        let childOwnerDecision = TodoItem(
            id: "todo_od_123",
            title: "内部决策项",
            agents: [TodoItem.Agent(machineID: "m1", sessionID: "s_work")],
            partOf: "parent_idle"
        )
        let childIdle = TodoItem(
            id: "child_idle",
            title: "空闲子任务",
            agents: [TodoItem.Agent(machineID: "m1", sessionID: "s_idle")],
            partOf: "parent_idle"
        )
        let parentViewOnly = TodoItem(id: "parent_view", title: "总待办（服务端视图汇总）")
        let doneParent = TodoItem(id: "parent_done", title: "已完成总待办", doneAt: .now)
        let childOfDone = TodoItem(
            id: "child_of_done",
            title: "子任务",
            agents: [TodoItem.Agent(machineID: "m1", sessionID: "s_work")],
            partOf: "parent_done"
        )

        let allTodos = [
            parentWorking, childWorking,
            parentWaiting, childWaiting,
            parentIdle, childDone, childOwnerDecision, childIdle,
            parentViewOnly,
            doneParent, childOfDone,
        ]
        let views: [String: TodoSummary] = [
            "parent_view": TodoSummary(phase: .working, section: .working, reason: .agentRunning, steps: TodoStepCount(done: 0, total: 2)),
            "parent_done": TodoSummary(phase: .working, section: .working, reason: .agentRunning, steps: TodoStepCount(done: 0, total: 1)),
        ]
        let todoStore = makeTodoStore(
            todos: allTodos,
            read: { _, _ in TodosPage(list: allTodos, views: views) }
        )
        await todoStore.refresh(api: FakeHub().client)

        let store = TasksStore(todoStore: todoStore, sessionLookup: { sessionsByID[$0.sessionID] })
        #expect(store.state(parentWorking) == .working)
        #expect(store.state(parentWaiting) == .waiting)
        #expect(store.state(parentViewOnly) == .working)
        #expect(store.state(parentIdle) == .notStarted)
        #expect(store.state(doneParent) == .done)
    }

    @Test func todosLogicTriageAndDetailRollUpActiveSubtasksWithoutAbsorbingNeedsYou() throws {
        let now = Date(timeIntervalSince1970: 1_800_000_000)
        let old = now.addingTimeInterval(-72 * 3600)
        let working = try makeSession(id: "s_work", state: .working)
        let waiting = try makeSession(id: "s_wait", state: .idle, waits: true)
        let asking = try makeSession(id: "s_ask", state: .needsYou)
        let lookup = TodosLogic.makeSessionLookup([working, waiting, asking])

        let parent = TodoItem(id: "parent_1", title: "发布前总待办", createdAt: old, updatedAt: old, origin: "c1")
        let childWork = TodoItem(
            id: "child_1",
            title: "子任务：跑编译",
            createdAt: now,
            updatedAt: now,
            agents: [TodoItem.Agent(machineID: "m1", sessionID: "s_work")],
            partOf: "parent_1"
        )
        let childWait = TodoItem(
            id: "child_2",
            title: "子任务：等 CI",
            createdAt: now.addingTimeInterval(-60),
            updatedAt: now.addingTimeInterval(-60),
            agents: [TodoItem.Agent(machineID: "m1", sessionID: "s_wait")],
            partOf: "parent_1"
        )
        let parentAskOnly = TodoItem(id: "parent_ask", title: "只有等回复子任务的总待办", createdAt: now, updatedAt: now)
        let childAsk = TodoItem(
            id: "child_ask",
            title: "需要确认的子任务",
            createdAt: now,
            updatedAt: now,
            agents: [TodoItem.Agent(machineID: "m1", sessionID: "s_ask")],
            partOf: "parent_ask"
        )

        let all = [parent, childWork, childWait, parentAskOnly, childAsk]

        #expect(TodosLogic.resolvedTodoStatus(parent, in: all, lookup: lookup) == .working)
        #expect(TodosLogic.hasActiveSubtasks(parent, in: all, lookup: lookup))
        #expect(TodosLogic.activeSubtasks(for: parent.id, in: all, lookup: lookup).map(\.todo.id) == ["child_1", "child_2"])

        // Working wins over waiting; waiting-only still rolls up as waiting.
        #expect(TodosLogic.resolvedTodoStatus(parent, in: [parent, childWait], lookup: lookup) == .waiting)

        // Needs-you child surfaces independently and is not absorbed onto the parent.
        #expect(TodosLogic.resolvedTodoStatus(parentAskOnly, in: all, lookup: lookup) == .notStarted)
        #expect(!TodosLogic.hasActiveSubtasks(parentAskOnly, in: all, lookup: lookup))

        // Triage moves even an older (>48h) idle parent into Working, including when search narrows to only the parent.
        let filtered = TodoListLogic.list(
            all,
            searched: [parent],
            filter: .all,
            lookup: lookup,
            now: now,
            restored: [:],
            calendar: .current
        )
        #expect(filtered.activeSubtasks[parent.id] == .working)
        #expect(filtered.result.groups(.working).map(\.lead.id) == [parent.id])
        #expect(filtered.result.groups(.shelved).isEmpty)
        #expect(filtered.result.groups(.other).isEmpty)

        // AssistantEntries lifts the parent in the tray from notStarted to working.
        let entries = AssistantEntries.split(
            conversation: "c1",
            main: "c1",
            todos: all,
            sessions: [working, waiting, asking],
            interactions: [],
            plans: [:],
            feed: [],
            now: now
        )
        let parentRow = entries.running.first { row in
            if case .task(let id, _, _) = row { return id == parent.id }
            return false
        }
        #expect(parentRow == .task(id: parent.id, status: .working, agents: 0))

        // TodoDetailView demotes "Hand to Agent" from primary pill whenever active subtasks exist.
        #expect(TodoDetailView.handToAgentProminent(canRetry: false, hasActiveSubtasks: false))
        #expect(!TodoDetailView.handToAgentProminent(canRetry: false, hasActiveSubtasks: true))
        #expect(!TodoDetailView.handToAgentProminent(canRetry: true, hasActiveSubtasks: false))
    }

    @Test func stoppedTaskMakesDoneTheOnlyPrimaryAction() {
        for state in [TaskState.followup, .unread] {
            #expect(TodoDetailView.completionProminent(open: true, state: state, canRetry: false, hasActiveSubtasks: false))
            #expect(!TodoDetailView.handToAgentProminent(canRetry: false, hasActiveSubtasks: false, completionProminent: true))
        }
        #expect(!TodoDetailView.completionProminent(open: false, state: .followup, canRetry: false, hasActiveSubtasks: false))
        #expect(!TodoDetailView.completionProminent(open: true, state: .working, canRetry: false, hasActiveSubtasks: false))
        #expect(!TodoDetailView.completionProminent(open: true, state: .followup, canRetry: true, hasActiveSubtasks: false))
        #expect(!TodoDetailView.completionProminent(open: true, state: .followup, canRetry: false, hasActiveSubtasks: true))
    }

    // MARK: - A to-do a run somewhere else is working on

    private func externalRun(_ status: TodoExternalRunStatus) -> TodoExternalRun {
        TodoExternalRun(source: "workflow", runId: TodoExternalRunID("run_1"), status: status, updatedAt: "2027-01-15T08:00:00Z")
    }

    @Test func todoItemDecodesExternalRunAndDropsMalformedOneWithoutLosingRow() throws {
        let running = try decode(#"{"id":"t_run","title":"Nightly import","external_run":{"source":"workflow","run_id":"run_1","status":"running","updated_at":"2027-01-15T08:00:00Z"}}"#, as: TodoItem.self)
        #expect(running.externalRun?.status == .running)
        #expect(running.externalRun?.runId == TodoExternalRunID("run_1"))

        let absent = try decode(#"{"id":"t_plain","title":"Buy stamps"}"#, as: TodoItem.self)
        #expect(absent.externalRun == nil)
        #expect(absent.title == "Buy stamps")

        // Not an object, and an object without its required fields: as if there were none, the to-do itself intact.
        for broken in [#""running""#, #"{"source":"workflow","status":"running"}"#, "7"] {
            let todo = try decode(#"{"id":"t_bad","title":"Send invoice","external_run":\#(broken)}"#, as: TodoItem.self)
            #expect(todo.externalRun == nil)
            #expect(todo.id == "t_bad")
            #expect(todo.title == "Send invoice")
        }

        // A state this app does not know is kept as it came, and is not a running one.
        let newer = try decode(#"{"id":"t_new","title":"Nightly import","external_run":{"source":"workflow","run_id":"run_1","status":"paused","updated_at":"2027-01-15T08:00:00Z"}}"#, as: TodoItem.self)
        #expect(newer.externalRun?.status == .unknown("paused"))
        #expect(!newer.worksOnExternalRun(view: TodoSummary(phase: .working, section: .working, reason: .agentRunning)))
    }

    @Test func externalRunReadsWorkingOnlyWhereNotStartedWouldShow() throws {
        let now = Date(timeIntervalSince1970: 1_800_000_000)
        let working = TodoSummary(phase: .working, section: .working, reason: .agentRunning)
        func todo(_ id: String, run: TodoExternalRunStatus? = .running, doneAt: Date? = nil, cancelledAt: Date? = nil,
                  startError: String? = nil, planID: String? = nil, agents: [TodoItem.Agent] = []) -> TodoItem {
            TodoItem(id: id, title: id, doneAt: doneAt, createdAt: now, updatedAt: now, origin: "c1", planID: planID,
                     startError: startError, cancelledAt: cancelledAt, agents: agents, externalRun: run.map { externalRun($0) })
        }
        let session = try makeSession(id: "s_work", state: .working)
        let lookup = TodosLogic.makeSessionLookup([session])

        let borrowed = todo("t_borrowed")
        let plain = todo("t_plain", run: nil)
        let ended = todo("t_ended", run: .done)
        let failedRun = todo("t_failed_run", run: .failed)
        let cancelledRun = todo("t_cancelled_run", run: .cancelled)
        let waitingRun = todo("t_waiting_run", run: .waiting)
        let stepped = todo("t_stepped")
        let noView = todo("t_no_view")
        let resting = todo("t_resting")
        let beingStarted = todo("t_being_started")
        let closed = todo("t_closed", doneAt: now)
        let cancelled = todo("t_cancelled", cancelledAt: now)
        let failedStart = todo("t_failed_start", startError: "computer offline")
        let planFailed = todo("t_plan_failed", planID: "plan_failed")
        let dispatching = todo("t_dispatching", planID: "plan_going")
        let staffed = todo("t_staffed", agents: [TodoItem.Agent(machineID: "m1", sessionID: "s_work")])
        let waits = try decode(#"{"id":"t_waits","title":"t_waits","origin":"c1","wait":{"kind":"person_reply","waiting_on":"Alex","reason":"Waiting for room quote","until":"2027-02-20T18:00:00Z"},"external_run":{"source":"workflow","run_id":"run_1","status":"running","updated_at":"2027-01-15T08:00:00Z"}}"#, as: TodoItem.self)
        #expect(waits.wait != nil)
        #expect(waits.externalRun?.status == .running)

        var views: [String: TodoSummary] = [:]
        for id in ["t_borrowed", "t_plain", "t_ended", "t_failed_run", "t_cancelled_run", "t_closed", "t_cancelled",
                   "t_failed_start", "t_plan_failed", "t_dispatching", "t_staffed", "t_waits"] { views[id] = working }
        views["t_waiting_run"] = TodoSummary(phase: .needsYou, section: .needsYou, reason: .ownerDecides)
        views["t_stepped"] = TodoSummary(phase: .working, section: .working, reason: .agentRunning, steps: TodoStepCount(done: 0, total: 2))
        views["t_resting"] = TodoSummary(phase: .todo, section: .todo, reason: .rest)
        views["t_being_started"] = TodoSummary(phase: .working, section: .working, reason: .starting)

        // The one judgment: only the open, unstaffed, stepless to-do whose run is running and that the hub files under
        // Working. Every other case keeps what it read before.
        #expect(borrowed.worksOnExternalRun(view: views[borrowed.id]))
        for other in [plain, ended, failedRun, cancelledRun, waitingRun, stepped, noView, resting, beingStarted, closed,
                      cancelled, failedStart, staffed, waits] {
            #expect(!other.worksOnExternalRun(view: views[other.id]), "\(other.id)")
        }

        // The tray: the row's words only. A plan whose start failed and one still being dispatched keep theirs.
        let plans = [
            "plan_failed": TaskPlan(id: "plan_failed", conversation: "c1", tasks: [
                PlanTask(title: "t_plan_failed", prompt: "Run", machine: "box", cwd: "/code", todoID: "t_plan_failed", error: "launcher missing"),
            ], state: .started),
            "plan_going": TaskPlan(id: "plan_going", conversation: "c1", tasks: [
                PlanTask(title: "t_dispatching", prompt: "Run", machine: "box", cwd: "/code", todoID: "t_dispatching"),
            ], state: .started),
        ]
        let all = [borrowed, plain, ended, failedRun, cancelledRun, waitingRun, stepped, noView, resting, beingStarted, closed,
                   cancelled, failedStart, planFailed, dispatching, staffed, waits]
        func split(_ todos: [TodoItem]) -> AssistantEntries.Result {
            AssistantEntries.split(conversation: "c1", main: "c1", todos: todos, sessions: [session], interactions: [],
                                   plans: plans, feed: [], now: now, views: views)
        }
        func status(_ id: String, in entries: AssistantEntries.Result) -> AssistantEntries.Status? {
            for row in entries.needsYou + entries.verify + entries.running + entries.shelved {
                if case .task(id, let status, _) = row { return status }
            }
            return nil
        }
        let entries = split(all)
        #expect(entries.externalRuns == [borrowed.id])
        #expect(status(borrowed.id, in: entries) == .notStarted)
        #expect(status(plain.id, in: entries) == .notStarted)
        #expect(status(ended.id, in: entries) == .notStarted)
        #expect(status(stepped.id, in: entries) == .working)
        #expect(AssistantEntries.status(planFailed, lookup: lookup, plans: plans, view: views[planFailed.id]) == .failed)
        #expect(AssistantEntries.status(failedStart, lookup: lookup, plans: plans, view: views[failedStart.id]) == .failed)
        #expect(!AssistantEntries.readsExternalRun(planFailed, status: .failed, superseded: false, starting: false, view: views[planFailed.id], now: now))
        #expect(!AssistantEntries.readsExternalRun(borrowed, status: .waiting, superseded: false, starting: false, view: views[borrowed.id], now: now))
        #expect(!AssistantEntries.readsExternalRun(borrowed, status: .notStarted, superseded: true, starting: false, view: views[borrowed.id], now: now))
        #expect(!AssistantEntries.readsExternalRun(borrowed, status: .notStarted, superseded: false, starting: true, view: views[borrowed.id], now: now))
        #expect(AssistantEntries.readsExternalRun(borrowed, status: .notStarted, superseded: false, starting: false, view: views[borrowed.id], now: now))
        #expect(status(dispatching.id, in: entries) == .notStarted)
        #expect(entries.starting.contains(dispatching.id))
        #expect(status(staffed.id, in: entries) == .working)

        // Its entry, its place and the count are those of the same to-do with no run bound.
        var unbound = borrowed
        unbound.externalRun = nil
        let before = split(all.map { $0.id == borrowed.id ? unbound : $0 })
        #expect(before.externalRuns.isEmpty)
        #expect(entries.running == before.running)
        #expect(entries.needsYou == before.needsYou)
        #expect(entries.shelved == before.shelved)
        #expect(ActionTrayContent(entries).count(.running) == ActionTrayContent(before).count(.running))
        #expect(ActionTrayContent(entries).externalRuns == [borrowed.id])

        #expect(AssistantEntries.statusWord(.notStarted, starting: false, externalRun: true) == TaskState.working.label)
        #expect(AssistantEntries.statusWord(.notStarted, starting: false, externalRun: false) == TaskState.notStarted.todoLabel)
        #expect(AssistantEntries.statusWord(.notStarted, starting: true, externalRun: false) == TaskState.notStarted.label)
        #expect(AssistantEntries.statusWord(.failed, starting: false, externalRun: true) == TaskState.failed.label)
        #expect(AssistantEntries.statusWord(.waiting, starting: false, externalRun: true) == TaskState.waiting.label)

        // The legacy detail's header: Working for the borrowed one only; steps, a covered failed start, a failed start
        // and a staffed to-do keep their order.
        func header(_ todo: TodoItem, rolled: TaskState? = nil, superseded: Bool = false) -> TaskState {
            TodoDetailView.headerStatus(todo, raw: TodosLogic.todoStatus(todo, lookup: lookup), rolled: rolled,
                                        superseded: superseded, view: views[todo.id])
        }
        #expect(header(borrowed) == .working)
        #expect(borrowed.statusLabel(header(borrowed)) == TaskState.working.todoLabel)
        for other in [plain, ended, failedRun, cancelledRun, waitingRun, noView, resting, beingStarted] {
            #expect(header(other) == .notStarted, "\(other.id)")
        }
        #expect(header(borrowed, rolled: .waiting) == .waiting)
        #expect(header(borrowed, superseded: true) == .done)
        #expect(header(failedStart) == .failed)
        #expect(header(staffed) == .working)
        #expect(header(closed) == .done)
        #expect(waits.statusLabel(header(waits)) == StateName.taskWaiting.text)
        // What the page offers reads the open steps, never this state.
        #expect(TodoDetailView.handToAgentProminent(canRetry: false, hasActiveSubtasks: false))
    }

    // MARK: - Settled plan coverage & superseded failed starts (#21809)

    @Test func settledPlanCardExcludesSkippedCoveredAndSupersededFromFailuresAndCounts() {
        let now = Date(timeIntervalSince1970: 1_800_000_000)
        let workingTodo = TodoItem(id: "t_work", title: "Run migration", createdAt: now, updatedAt: now)
        let supersededFailed = TodoItem(
            id: "t_sup",
            title: "Fix login timeout",
            createdAt: now.addingTimeInterval(-120),
            updatedAt: now.addingTimeInterval(-120),
            planID: "plan_batch",
            startError: "computer offline"
        )
        let activeReplacement = TodoItem(
            id: "t_cover",
            title: "Fix login timeout",
            createdAt: now.addingTimeInterval(-60),
            updatedAt: now.addingTimeInterval(-60)
        )
        let realFailed = TodoItem(
            id: "t_real_fail",
            title: "Audit firewall rules",
            createdAt: now.addingTimeInterval(-120),
            updatedAt: now.addingTimeInterval(-120),
            planID: "plan_batch",
            startError: "launcher missing"
        )

        let plan = TaskPlan(
            id: "plan_batch",
            conversation: "conv_1",
            tasks: [
                PlanTask(title: "Run migration", prompt: "Run", machine: "box", cwd: "/code", todoID: "t_work"),
                PlanTask(
                    title: "Sync docs",
                    prompt: "Sync",
                    machine: "box",
                    cwd: "/code",
                    error: "stale overlap error",
                    skipped: true,
                    coveredBy: PlanTaskCoveredBy(todoId: TodoID("t_docs"), todoTitle: "Update API docs", todoUrl: "/todos/t_docs", auto: true)
                ),
                PlanTask(title: "Fix login timeout", prompt: "Fix", machine: "box", cwd: "/code", todoID: "t_sup", error: "computer offline"),
                PlanTask(title: "Audit firewall rules", prompt: "Audit", machine: "box", cwd: "/code", todoID: "t_real_fail", error: "launcher missing"),
            ],
            state: .started
        )

        let summary = PlanCard.settledSummary(
            plan: plan,
            todos: [workingTodo, supersededFailed, activeReplacement, realFailed],
            views: [:],
            now: now
        )
        #expect(summary.dispatchedCount == 3, "pre-skipped/covered task must not inflate dispatched count")
        #expect(summary.failed.map(\.title) == ["Audit firewall rules"], "only genuine uncovered failures stay red")
        #expect(summary.covered.count == 2)
        #expect(summary.covered[0].taskTitle == "Sync docs")
        #expect(summary.covered[0].todoID == "t_docs")
        #expect(summary.covered[0].todoTitle == "Update API docs")
        #expect(summary.covered[1].taskTitle == "Fix login timeout")
        #expect(summary.covered[1].todoID == "t_cover")
        #expect(summary.covered[1].todoTitle == "Fix login timeout")

        // All-covered multi-task plan uses a calm covered header instead of "Started 0 tasks".
        let allCoveredPlan = TaskPlan(
            id: "plan_all_covered",
            conversation: "conv_1",
            tasks: [
                PlanTask(title: "Task A", prompt: "A", machine: "box", cwd: "/code", skipped: true,
                         coveredBy: PlanTaskCoveredBy(todoId: TodoID("t_a"), todoTitle: "Existing A")),
                PlanTask(title: "Task B", prompt: "B", machine: "box", cwd: "/code", skipped: true),
            ],
            state: .started
        )
        let allCovered = PlanCard.settledSummary(plan: allCoveredPlan, todos: [], views: [:], now: now)
        #expect(allCovered.dispatchedCount == 0)
        #expect(allCovered.failed.isEmpty)
        #expect(allCovered.covered.count == 2)
        #expect(allCovered.headerText == String(localized: "\(2) covered [Plan Card]"))
    }

    @Test func tasksStoreMarksSupersededFailedStartDoneAndOpensCoveringTodo() {
        let now = Date(timeIntervalSince1970: 1_800_000_000)
        let failed = TodoItem(
            id: "f_sup",
            title: "Ship telemetry patch",
            createdAt: now.addingTimeInterval(-120),
            updatedAt: now.addingTimeInterval(-120),
            startError: "computer offline"
        )
        let replacement = TodoItem(
            id: "a_cover",
            title: "Ship telemetry patch",
            createdAt: now.addingTimeInterval(-60),
            updatedAt: now.addingTimeInterval(-60)
        )
        let genuineFail = TodoItem(
            id: "f_real",
            title: "Rotate secrets",
            createdAt: now.addingTimeInterval(-120),
            updatedAt: now.addingTimeInterval(-120),
            startError: "no launcher"
        )

        var openedTodos: [String] = []
        let todoStore = makeTodoStore(todos: [failed, replacement, genuineFail])
        let store = TasksStore(todoStore: todoStore, toast: { _ in }, openTodo: { openedTodos.append($0) })

        #expect(store.state(failed) == .done)
        #expect(store.state(genuineFail) == .failed)
        let info = store.supersededInfo(for: failed, now: now)
        #expect(info?.todoID == "a_cover")
        #expect(info?.todoTitle == "Ship telemetry patch")

        store.openCoveringTodo(id: info?.todoID)
        #expect(openedTodos == ["a_cover"])
    }
}
