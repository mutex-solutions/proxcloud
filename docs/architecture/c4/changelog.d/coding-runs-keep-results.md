## 2026-12-31: Keep the key and the worker of a coding turn until its result is saved

**What changed:** Starts, messages and the deletion of a model key take the project's row lock. A key is not deleted while an unfinished turn uses it, and a start or a message checks its key again under that lock. While the deletion of its project is only scheduled, a `coding.turn/v1` job starts no agent and waits (the dispatch of a turn takes the project's row lock too, so it comes either before the scheduling or not at all), but it follows and saves a turn whose agent has started. It ends once the teardown has begun. A task keeps the requested time limit apart from the one of the present turn.

**Why:** The worker needs the key to search the change for it before the change is stored, and a scheduled deletion can be cancelled, by when the sandbox of the turn may have ended.

**Diagrams updated:** None.
