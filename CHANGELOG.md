# Changelog

All notable changes to this project are documented in this file. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/).

## [Unreleased]

### Added

- [`bench mixed`](https://github.com/cristiangirlea/llm-agent-benchmark/pull/4) compares local
  chat latency and throughput with and without embedding batches. The JSON report marks
  a comparison invalid if it cannot confirm overlap in every paired round.

### Fixed

- A sweep refuses to reuse an existing timestamped result directory, preserving the
  previous sweep's evidence. Retry in a later second or use a different output directory.

[Unreleased]: https://github.com/cristiangirlea/llm-agent-benchmark/commits/master
