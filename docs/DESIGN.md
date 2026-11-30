# Design notes

**English** · [简体中文](DESIGN.zh-CN.md)

## Overall architecture

```
JS (V8)                    C ABI (Node-API 8)                 Go
──────                     ──────────────────                 ──
addon.node  ◄──load──►  host process (exports napi_*)  ◄──cgo──►  package napi
   │                                                         │
   │  napi_register_module_v1 ◄───── //export ─────────────  package entry
   │  napiGoExecuteCallback  ◄───── //export ─────────────   callback trampoline
   └── value exchange: napi_value ↔ napi.Value(unsafe.Pointer)
```

- **Stable C ABI only.** `NAPI_VERSION=8`, resolved entirely against the
  process that loads the addon: by the dynamic loader on Linux/macOS, by the
  binding itself on Windows (see "How the Node-API functions are found on
  Windows"). Nothing links against V8 or Node.js and nothing touches C++.
- **Headers are vendored.** `include/node/` holds the official `node_api.h` /
  `js_native_api.h` (MIT). The `#cgo` directives in `napi/cgo.go` wire them up,
  so users install no Node.js components at all.

## How the cgo code is organised

Two hard cgo constraints dictate the file layout:

1. **A preamble is per-file.** Shared C declarations live in
   `napi/napi_preamble.h`, and every cgo-using file does
   `#include "napi_preamble.h"`.
2. **A `//export` C wrapper is visible only to the file that declares it.**
   Other files obtain those function pointers through `extern` prototypes in the
   preamble header (the linker resolves them to the same symbol). Every
   trampoline lives in `napi/registry.go`.

## Callback bridging (the trampoline)

Every Go function exposed to JS goes through one trampoline:

```
JS calls f(x)
  → node calls napiGoExecuteCallback(env, cbinfo)      // C wrapper
     → napi_get_cb_info to fetch the data pointer      // = box pointer
     → loadBox: cgo.Handle → cbData{cb}                // Go-side registry
     → cb(env, cbinfo)                                 // the user's Go function
     → returns napi_value (nil = undefined)
```

- **The box.** A pointer slot allocated with C `malloc` holding a `cgo.Handle`.
  This sidesteps Go's `unsafe.Pointer` rules (the uintptr→pointer conversion
  happens in C), so the handle can legally live in a C struct's `void *data`.
- **Automatic cleanup: a callback box belongs to its function.** `CreateFunction`
  registers a `napi_add_finalizer` on the function object; when JS collects it,
  the finalizer deletes the cgo handle and frees the box. `DefineProperties`
  follows the same rule for every method, getter and setter: the binding creates
  the function itself (a method is then defined as a data property holding it,
  an accessor through `Reflect.defineProperty`), so each one owns its box.

  The boxes used to hang off the *host object* instead, and that was a
  use-after-free. A method read off an object (`const m = obj.m`) or an accessor
  taken from its property descriptor is an ordinary function that outlives the
  object; once the object was collected its boxes were freed, and the next call
  ran whichever Go callback had been handed the recycled storage. Measured: the
  extracted method returned another function's result, with no error anywhere.
  No object's death says anything about whether a function is still callable —
  only the function's own does.

  `DefineClass` is the one exception, and only because of the engine behaviour
  described under "Known limitations": prototype members are built from
  templates, so the binding cannot own those functions, and their boxes are tied
  to the class constructor (`napiGoPropsFinalizeCallback`). That is sound because
  the engine never collects a class, so the constructor outlives them all.
- **One box even with a user finalizer.** `Wrap` / `CreateExternal` /
  `AddFinalizer` / `SetInstanceData` pack "Go value + user finalizer" into a
  single `finalizePayload` box rather than occupying the data slot and the hint
  slot separately. The reason: after `napi_remove_wrap` the engine never calls
  that finalizer again, so a separate hint box would leak forever (probe
  measurement: 5000 `Wrap`+`RemoveWrap` cycles leaked 5000 boxes). With one box,
  `Unwrap` / `RemoveWrap` can hand the value back and free the box in the same
  step, keeping the books exact. `SetInstanceData` likewise frees the box it
  replaces — the engine lets you overwrite the slot without calling the old
  data's finalizer (its source simply does `delete old_data`).
- **Crash guards.** For the APIs that crash when misused, the Go side keeps a
  live set and turns a use-after-free into `napi_invalid_arg`:
  `DeleteReference` and the reference operations (`liveRefs`),
  `ResolveDeferred`/`RejectDeferred` (`liveDeferreds` — a second settle makes the
  engine unconditionally `delete deferred_ref`), and
  `AsyncWork.Delete/Queue/Cancel` (a state machine). Measured, those three
  misuse classes were `0xC0000374` (heap corruption), `0xC0000028` and
  `0xC0000005` (access violation); now they only return errors. In the same
  spirit, invalid descriptors (a `PropertyDescriptor` with no name, an empty
  `ClassDescriptor`, a nil constructor) are rejected before reaching the engine —
  a NULL name is a dereference crash (`0xC0000028`).
- **Panic safety.** Every trampoline `defer recover()`s. A panic on the JS thread
  becomes a `napi_throw_error` (the process survives); on a pool thread (async
  work `execute`) it is logged. Converting a message to a C string is always a
  paired `C.CString`/`C.free` — an early version missed the `free`, leaking 31MB
  of C heap over 20k 1KB panics.
- **Release must be a `defer`.** Every `freeBox` inside a trampoline must not be
  inlined after the user callback: Go's `recover()` ends the function outright,
  so once a panic is thrown, the statements after it never run (measured: 2000
  panicking finalizers pinned 2000 boxes forever). There must also be exactly
  **one** release site per function — inline release plus a release in the
  recover branch is a double free, and the C `free` has already run, so it
  corrupts the heap. Type assertions in trampolines always use the `, ok` form:
  a failed assertion both panics and skips the release.
- **DebugStats.** `boxHandle`/`freeBox` maintain atomic counters; the stress
  suite asserts `outstanding == baseline` to prove there is no leak.

## Thread model

| Context | Allowed |
|---|---|
| JS thread (callbacks, TSFN payloads, async complete) | everything |
| libuv pool thread (async work `execute`) | pure Go only; never touch a `Value` |
| Any goroutine | only `ThreadsafeFunction.Call/Acquire/Release/Ref/Unref` |
| GC finalizer (on the JS thread, during GC) | "basic" APIs only; we do pure Go cleanup |

The registry (cgo handles plus atomic counters) is itself thread-safe and is
covered by `napi/registry_test.go` under `-race`.

## Value lifetime rules (from the Node-API docs plus measurement)

1. A `napi.Value` received by a callback is valid only within that callback's
   scope. **Capturing it in a closure and using it later is undefined
   behaviour** (stress scenarios #15's NaNs and #18's 300 leaked boxes are the
   evidence). To keep it, use `CreateReference` and release it from a finalizer
   on the host object (see the `makeStepper` example).
2. **A strong reference plus a JS closure forms an unreclaimable cycle** (the ref
   pins `jsLevel`, `jsLevel`'s closure holds `goStep`, so `goStep`'s finalizer
   never fires). Break the cycle on the JS side (assign null) or avoid capturing.
3. **Synchronous reentrancy is bounded by the V8 JS stack** (stress #15: stack
   overflow at 1000 levels). Turn deep recursion into promises or TSFN calls.
4. **Releasing a TSFN while its queue is not drained**: node dispatches the
   backlog with a NULL env (just to free the data). The binding discards it
   safely and reclaims the boxes, but your closure never runs. The correct
   pattern is to release from a drain-marker payload (see `tsfnFlood` in
   `stress/main.go`).
5. **TSFN and the event loop**: a referenced TSFN keeps the loop alive; once
   unreferenced, node may exit before dispatching if the main thread holds no
   other handle.
6. A buffer/array-buffer `[]byte` view is valid only while the JS object lives.

## Handle identity: tokens, not engine pointers

Every handle the engine hands back (`napi_ref`, `napi_deferred`,
`napi_async_context`, `napi_handle_scope`, `napi_callback_scope`,
`napi_threadsafe_function`) is a raw pointer, and the engine performs **no
validation** on it. The binding therefore has to keep its own books and reject
handles that were already returned rather than forwarding them —
`napi_delete_reference` and friends are literally a `delete`, and a second call
is a double free.

**The key design decision: the bookkeeping key must not be the engine pointer.**
The C++ heap allocator hands the address of a just-freed object straight to the
next same-sized allocation, so a stale handle "becomes" the name of a live
object: the live-set lookup succeeds, the operation is allowed through, and the
thing that gets destroyed is one the caller never mentioned. Measured (64 rounds
of create/release until the address is recycled):

| Handle | Address recycled | Stale operations allowed |
| --- | --- | --- |
| `napi_ref` | 28 | 28 |
| `napi_handle_scope` | 8 | 8 |
| `napi_deferred` | 1 | 1 |
| `napi_async_context` | 1 | 1 |

The `napi_deferred` row has the worst failure mode: **not a crash but a wrong
value** — the stale handle settles a *live* promise, leaving the one that should
have settled pending forever.

The fix lives in `napi/handle_token.go`: allocate a Go object per handle and use
**its address** as the handle value the caller sees (the type stays
`unsafe.Pointer`), with the engine pointer kept only in the token table.

- Go never gives two **live** objects the same address, so a token is unique.
- A token has two holders: the caller's variable (GC scans `unsafe.Pointer`) and
  the token table. As long as either holds it, the address cannot be reclaimed,
  so a stale token can never be "taken over" by a fresh handle.
- Therefore "already returned" is decidable rather than probabilistic.
- Each handle kind gets its own token table (`tokenSet`): handing a `Ref` token
  to `CloseHandleScope` is rejected instead of being reinterpreted.

**Tokens go when their environment does — but not a moment earlier.** An
environment frees every handle it still owns when it shuts down, whether or not
the addon released them, and addons routinely keep references (a constructor, a
callback) for as long as the environment runs. Those tokens used to stay in
their tables for the life of the process: measured with Workers that each kept
5000 references, 109 bytes per reference were never given back. Each token now
records the environment that owns it, and the tables are cleared of an
environment's tokens once it has shut down.

The timing is the delicate part. The environment runs the addon's remaining
finalizers as the very last step of its shutdown, and a finalizer deleting a
reference it owns — the documented way to release one — has to find its token.
An ordinary cleanup hook runs *before* those finalizers; dropping the tokens
there made that `DeleteReference` return `napi_invalid_arg` (measured). So the
binding uses two hooks. The first, registered when an environment's first token
is issued, only registers the second. Node.js drains its cleanup hooks in
batches, and a hook added during a batch waits for the next one — which comes
after the hook that tears the Node-API environment down and runs its
finalizers. The second hook is the one that clears the tables.

Tokens point at a per-environment record rather than at the `napi_env` address,
because the engine reuses that address for the next environment and a new
Worker must not be mistaken for the one that just ended. The bookkeeping costs
one more map lookup per handle: measured, a handle-scope open/close went from
about 195 ns to about 225 ns.

This is also why `AsyncWork` was correct from the start — it is a Go struct
pointer, unique by construction — and why a `ThreadsafeFunction` holds a pointer
to its Go-side state instead of a token: that state has to exist anyway, and it
is just as unique. Tokens simply extend the same fact to the objects the engine
allocates.

## worker_threads (multiple environments)

Several Workers inside one process share a single Go runtime when they
`require` the **same addon file path** (Windows `LoadLibrary` de-duplicates by
path and shares the reference count). Stress scenario #16 verifies 4 workers plus
the main environment, 5 environments total, working concurrently on one runtime.

**The addon pins itself in memory when it is loaded.** Node.js closes an
addon's library handle when the environment that loaded it is destroyed. If that
environment was the only holder — the addon was required only inside a Worker,
or the Worker loaded its own copy of the file — the close is the last reference
and the library is unmapped. The Go runtime inside it cannot be shut down: its
scheduler, collector and monitor threads are still running, now in freed memory.
Measured on Windows with Node.js 22:

| Layout | Without the pin | With the pin |
| --- | --- | --- |
| Same path in the main thread and the workers | works (the main thread keeps the reference) | works |
| Required only by a Worker | `0xC0000005` after the Worker exits | works, and loads again later |
| Main thread holds the file, the Worker a copy of it | `0xC0000005` after the Worker exits | works |
| Two copies required on one thread | works | works |

The last row is what identifies the cause: two Go runtimes in one process run
side by side, so it is the unload that crashes, not the second runtime. An early
version of the stress suite loaded a copy per worker and hit a 100% reproducible
segmentation fault, which was put down to "multiple Go runtimes conflict";
sharing the path made it disappear only because the main thread then held the
library.

`napi/pin_windows.go` pins with `GetModuleHandleEx(GET_MODULE_HANDLE_EX_FLAG_PIN)`.
`napi/pin_darwin.go` takes an extra `dlopen` reference with `RTLD_NODELETE`; it
is the same idea but has not been measured the way the Windows path has — the
worker-only check in the functional suite exercises it in CI. ELF platforms need
nothing: the Go linker already links a c-shared library with `-z nodelete`.

A shared path is still the right layout. Every copy is a separate Go runtime
with its own heap, threads and package-level state — a value one copy stores in
a Go global is invisible to the other — and no copy is ever unloaded.

## Registration protocol

- `napi_register_module_v1` (`//export`, lands in the DLL export table): node
  calls it on load; it creates the functions registered with `entry.Export` one
  by one and attaches them to `exports`.
- `node_api_module_get_api_version_v1`: returns 8, the equivalent of the
  `NAPI_MODULE` macro's version probe, which node uses to check ABI
  compatibility.

## How the Node-API functions are found on Windows

A PE DLL may not contain unresolved symbols, so Linux's
`--unresolved-symbols=ignore-all` route is not available: every `napi_*`
function the binding calls has to be defined at link time.

The usual answer is the one this module used to take — link `node.lib`, the
import library of `node.exe`. That writes the **file name** of the host into the
addon's import table, and the Windows loader then looks for a module called
`node.exe`. Measured, with a renamed copy of `node.exe` as the host:

| Host | Result |
| --- | --- |
| `node.exe` | loads |
| any other name, no `node.exe` on `PATH` | `ERR_DLOPEN_FAILED`: "The specified module could not be found" |
| any other name, a `node.exe` on `PATH` | silent exit, `0xC0000028` |

In the last row the import is satisfied by that other file — a second Node.js
image, never initialised — instead of by the host. "Any other name" is not
exotic: it is `electron.exe`, every single-executable application, and any
embedder. node-gyp works around it with a delay-load hook
that redirects `node.exe` to the running executable, which needs MSVC's
delay-load support; GNU `ld` has no equivalent short of shipping
toolchain-specific delay-import libraries.

So the addon imports nothing from the host (`napi/host_windows.c`):

- Every `napi_*` function is **defined in the addon** as a jump through a
  function pointer. The list comes from the vendored headers at
  `NAPI_VERSION 8` (`napi/host_symbols.h`, written by `go generate ./napi`).
- When the addon is loaded, `napi_go_bind_host` fills the pointers in with
  `GetProcAddress`, from the first of these that exports Node-API: the
  executable itself (`node.exe`, `electron.exe`, a single-executable
  application), then `libnode.dll` (Node.js built as a shared library; the
  fallback node-gyp's hook uses too) and `node.dll`.
- A function the host does not export keeps a stand-in that returns
  `napi_generic_failure`, and the error carries an explanation, so an old host
  fails with a message instead of a jump through a null pointer.

The headers declare the functions `__declspec(dllexport)` on Windows, which
would put all of them in the addon's own export table once it defines them;
`napi_preamble.h` empties `NAPI_EXTERN` to prevent that. The cost of the scheme
is one indirect jump per call, which does not show up next to the cgo
transition (measured: the same per-call times before and after).

Measured with a renamed copy of `node.exe`, which now loads the addon and runs
it. Electron and single-executable applications export Node-API from their
executable in the same way but have not been tried.

What it changes for callers: C code of your own that calls `napi_*` functions
directly needs no link flags on Windows — the functions are defined by package
`napi`, in the same shared library (the `probe` package's raw probes work this
way). But nothing is linked against the host any more, so code that used *other*
symbols of `node.exe` through the bundled `node.lib` — libuv, V8 — has to bring
its own import library.

## Known limitations

- **The engine frees a threadsafe function on its own schedule, and two
  generations of it disagree about when.** Every function that takes the handle
  dereferences it unchecked, so "when" decides what is a use-after-free
  (`node_api.cc`, class `ThreadSafeFunction`):

  | Engine | The object is freed | The use-after-free |
  | --- | --- | --- |
  | Node.js 18, 20, 22, and 24 up to 24.13 | as soon as it has been finalized, whatever its thread count says | any call after finalization, including the release a thread still "owes" |
  | Node.js 24.14 and later | once it has been finalized *and* every thread has released | one call more than the threads held |

  Finalization follows the last release, an abort, **or the environment shutting
  down** — the last with no call from the addon at all. Measured on Node.js
  22.22.2, Windows:

  | Sequence | Result |
  | --- | --- |
  | A goroutine calls a function whose Worker was terminated | `0xC0000005` |
  | Raw Node-API: `create(2) + abort + release` (same turn, no loop turn) | all `napi_ok` |
  | Raw Node-API: `create(2) + abort` → one loop turn → `acquire` | `0xC0000028` |
  | Raw Node-API: `create(2) + abort` → one loop turn → `release` | `0xC0000028` |
  | Four threads blocked behind a full queue of one, then abort | one returns `napi_closing`, three stay blocked for good |

  `0xC0000028` is `STATUS_ASSERTION_FAILURE`, which on Windows is the classic
  symptom of entering a **deleted `CRITICAL_SECTION`** — the engine's mutex went
  away with the object. Thread counts 1/2/3 and bounded/unbounded queues all
  behave the same. The last row is the engine waking one waiter (`Signal`) where
  it has to wake them all.

  The one thing both generations agree on is the finalize callback: it runs on
  the loop thread while the object is still allocated. The binding's handling
  (`tsfnState` in `napi/async.go`) is built on that single point:

  - Every call into the engine holds a read lock; the finalizer takes the write
    lock, so it waits out the calls already inside the engine and none can start
    afterwards.
  - Inside the finalizer the binding hands back every thread count Go still
    holds. The newer engine can then delete the object at once instead of
    waiting for releases that will never be forwarded; for the older one it
    changes nothing. Nothing leaks on either.
  - From then on **everything returns `napi_closing` and nothing is forwarded**.
    That holds after an abort too, including the "remaining threads release"
    step the Node-API documentation recommends for winding down — on the older
    engines that release is the faulting call.
  - The engine is never asked to block. `Call(..., napi.Blocking)` queues
    without blocking and, when the queue is full, waits in Go for a dispatch.
    That is what makes it possible to wait for the calls in flight, and it wakes
    every blocked caller when the function ends.

  What remains: code holding a `ThreadsafeFunction` is not told that its
  environment went away until its next call returns `napi_closing`. All of the
  above is measured on Node.js 22, the older engine. The newer engine's path is
  derived from its source; CI runs the same checks on Node.js 24, which ships it.

- Node-API 9/10 APIs (external strings, property keys, syntax errors, module file
  names, …) are deliberately unbound: they would introduce new symbol
  dependencies and break the "build once, load anywhere" promise.
- clang with the MSVC target compiles and links, but Go runtime initialisation
  hangs at load time; under investigation (suspected interaction between the Go
  runtime and the TLS/startup path of lld-link output). MinGW gcc is the
  supported toolchain.
- On Windows, finalizers during worker-env teardown run on the worker thread; the
  binding only frees memory there, which is safe — but a user finalizer must not
  call Node-API.
- **`DefineClass` boxes are pinned by the engine; this is engine behaviour the
  binding cannot avoid.** `napi_define_class` uses a V8 `FunctionTemplate`, and
  V8 caches the instantiated class/constructor in a `FixedArray` on the
  `NativeContext`, strongly referenced by the template's serial number
  (`TemplateInfo::CacheTemplateInstantiation`, falling back to a global cache
  once the fast cache is full), and that cache **is never cleared for the
  lifetime of the context**. Every class object and its box therefore live until
  the environment exits — measured: `classChurn(300)` leaks 669 boxes with no
  change after 12 forced GCs, while objects from `DefineProperties` /
  `CreateFunction` / `Wrap` / `AddFinalizer` / `CreateExternal` collect normally
  (control group Δ0). Reproduced with raw C calling `napi_define_class`
  directly, which proves it is unrelated to the binding. Conclusion: **treat
  `DefineClass` as a one-time module-initialisation operation** (define a fixed
  set of classes at the top level) and keep it out of hot paths.
- **The engine has a family of handle-taking APIs that use a bare `delete`, so
  the binding must maintain live sets itself.** `napi_delete_reference`,
  `napi_remove_async_cleanup_hook`, `napi_async_destroy` and the
  `napi_close_handle_scope` family all `delete <pointer>` directly, and beyond a
  NULL check (and the scope counters) **there is no way to tell whether a handle
  is still valid**. Measured failure modes:

  | Misuse | Engine behaviour | Exit code |
  |---|---|---|
  | `DeleteReference` twice | bare `delete` | `0xC0000374` |
  | `RemoveAsyncCleanupHook` twice | bare `delete` | `0xC0000028` |
  | `AsyncDestroy` twice | bare `delete` | `0xC0000374` |
  | `AsyncDestroy` with a foreign pointer | bare `delete` | `0xC0000028` |
  | Closing a non-innermost scope twice | counter has slack → `delete` twice | `0xC0000374` |
  | Closing an escapable scope through the plain entry point | object reinterpreted | undefined |

  Note that `napi_close_handle_scope`'s counter **only prevents underflow** (it
  returns `napi_handle_scope_mismatch` only when `open_handle_scopes == 0`), so
  with another scope still on the stack it cannot stop a double close — which is
  exactly the easiest misuse to write. The binding's answer is a token set per
  handle family (`refTokens`, `deferredTokens`, `asyncContextTokens`,
  `callbackScopeTokens`, `handleScopeTokens`, `escapableScopeTokens`,
  `asyncCleanupTokens`), checked **before** anything is handed to the engine,
  returning `napi_invalid_arg` on a hit. The cost is one map operation per handle scope (~20ns uncontended),
  negligible next to the cgo boundary itself, and the payoff is that misuse no
  longer corrupts the heap.
- **`AsyncCleanupHookFunc` must close its own handshake.** The engine treats an
  async cleanup hook as an **asynchronous handshake**: only the handle's
  destructor calls `AsyncCleanupHookInfo::done_cb_` (and thus
  `DecreaseWaitingRequestCounter`), and that destructor only runs inside
  `napi_remove_async_cleanup_hook`. If the callback never calls it, **process
  exit blocks forever** (measured: the hook ran, the process was still alive
  after 5 seconds, and had to be killed with `SIGTERM`). The binding cannot paper
  over this — it can only guarantee that calling it is safe and that a repeat
  call returns an error; it cannot call it for you.
- **A work item whose environment is shutting down is refused, not deleted, so
  its box is not released.** The engine's part of an `AsyncWork` outlives the
  environment that created it, and `napi_delete_async_work` on the survivor
  releases a `v8::Global` that belongs to the destroyed isolate: measured as
  SIGSEGV on Linux and macOS and `0xC0000028` on Windows, on Node.js 20, 22, 24
  and 26, and identical from a hand-written C addon — so the engine's contract
  is "delete the item before its environment goes away". `AsyncWork` therefore
  records its environment and answers `napi_invalid_arg` from `Delete`, `Queue`
  and `Cancel` once that environment has shut down. The cost: for a work item
  that races an environment teardown, the box holding its callbacks (and
  whatever they reference) stays allocated until the process ends. Making this
  exact would need a signal for "the isolate is really gone", which lies later
  than the cleanup hook the binding has; the conservative boundary is
  deliberate, and leaking one box beats releasing an object of a dead isolate.
- **A callback that returns with a handle scope open has it closed for it.**
  Node.js checks after every callback that `open_handle_scopes` is what it was
  before it and aborts the process when it moved (`js_native_api_v8.h:94`).
  That included the documented error path: `CloseEscapableHandleScope` correctly
  refuses a plain scope with `napi_invalid_arg`, and the process then died at the
  end of the very callback that reported it — measured as SIGABRT on Linux and
  macOS, `exit 134` (node's `ExitCode::Abort`, normalised on purpose) on
  Windows. The trampolines now close what the callback left, innermost first, and
  say so on stderr. The values in those scopes are dead once the callback
  returns, so nothing that worked before stops working; the trade is that the
  misuse is no longer fatal, and a caller who wants to treat it as a hard error
  has nothing but that stderr line to observe it.
