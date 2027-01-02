// Package runtimetest provides shared sessionruntime composition test
// scaffolding for kernel adapter and integration tests: clocks, a recording
// group store, cold-load fail seams and an observing invoker decorator,
// manager and runtime setup, snapshot readers, and secret-leak assertions.
//
// Start with [NewRecordingStore], [NewManager], [CreateRuntime], and
// [LoadRuntime]; [DefaultPolicies] supplies bounded defaults. The clocks
// ([WallClock], [FrozenClock], [GateClock], [FakeClock]) each implement
// resourcegroup.Clock. [FailInvoker], [FailExecutor], and [ObservingInvoker]
// instrument model and tool seams.
//
// It is a kernel-internal test helper and must never be imported by core
// production packages.
package runtimetest
