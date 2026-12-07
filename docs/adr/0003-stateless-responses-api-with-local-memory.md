# 0003: Stateless OpenAI Responses API with Local SQLite Memory

The `brain` module invokes OpenAI's Responses API (`POST /v1/responses`, streaming SSE) with `store: false` and explicit per-turn `input` items assembled from local SQLite, rather than delegating session continuity to server-side `previous_response_id`.

## Considered Options

- **Stateful `previous_response_id` chaining**: reduces request payload size on official OpenAI endpoints, but breaks across third-party OpenAI-compatible gateways that do not persist response trees, prevents deterministic mid-conversation privacy downgrades (for example, when speaker identity changes in a shared room), and couples local memory/compaction rules to an external vendor store.
- **Legacy `/v1/chat/completions`**: widely supported, but lacks Responses API's unified structured item stream (`response.output_text.delta`, `response.function_call_arguments.done`, typed output items) used to cleanly trigger mid-turn cached placeholders and tool loops.

## Consequences

- `memory` remains the single source of truth for `Room`, `Household`, `Member`, and `Session` context; switching LLM providers or self-hosted gateways requires zero migration of conversation history.
- Within a multi-round tool turn, `brain` preserves the round's returned assistant `output` items verbatim—including any `reasoning` items and all `function_call` items—and appends one `function_call_output` per `call_id` before re-submitting `input` to `POST /v1/responses`.
- Static household rules and stable context sit at the front of `instructions`, while volatile per-turn timestamps and state deltas travel in the latest user input item so upstream prefix caches remain maximally reusable.
