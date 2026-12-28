# Corrections that became checks

When a mistake is caught, it gets a check that stops it from coming back. "Agent" is the coding agent that wrote the code.

| Date | What went wrong | Caught by | What blocks it now |
|---|---|---|---|
| 2026-12-26 | The agent's Store let callers request any state change, and saved a job's details separately from its state, so a crash could leave one without the other | Human review | One `Mark` method per allowed move, and `TestOnlyDocumentedMoves` |
| 2026-12-26 | The agent removed containers as soon as GitHub reported the job complete, which killed runners that were still exiting | Running real jobs | `Finish` waits for the exit, and `TestFinishLetsContainerExit` |
| 2026-12-26 | The agent's scripts piped into `grep -q` under `pipefail`, which can report "not found" after finding a match | `shellcheck` | `shellcheck` in `check.sh` |
| 2026-12-27 | After a crash, the agent's Scaler and Reconciler could remove the same container at once, and the one Docker refused logged a false error | Crash test on a real server | `Remove` waits until the container is gone, and `TestRemoveAtTheSameTime` |
