# Execution client changelog

Changes to the public API follow [COMPATIBILITY.md](COMPATIBILITY.md).

## [Unreleased]

### Added

- Initial public `github.com/stacklok/mecatl/environment/executionclient` module:
  the execution-provider client (`executionclient`), the executor `Workspace` and
  `CommandRunner` client (`executorclient`), the protocol types (`executionenv`),
  test certificates (`executionclienttest`), and the generated
  `mecatl.execution.v1` and `mecatl.executor.v1` Go contracts.

This is an extraction without runtime or wire-behavior changes. Minimum provider:
the first Mecatl release that contains this module's source.
