// Package reaper reaps the processes a managed sandbox container's PID
// namespace hands to its PID 1 (ADR 0094). A process whose parent exits is
// re-parented to PID 1, and once it exits only PID 1 can wait for it: until
// then it stays a zombie and counts against the container's process limit.
//
// The agent container's PID 1 starts the supervisor again as its only child
// and reaps everything (RunInit); the checkpoint helper, which starts no
// process of its own, reaps in place (ReapOrphans). Off Linux, or in a
// process that is not PID 1, both do nothing.
package reaper
