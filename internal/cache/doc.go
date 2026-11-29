// Package cache defines the stores that a build's content and records live in, and implements them locally.
//
// # Invariants
//
// ContentStore holds blobs by digest: graphs, source files, trees and logs.
// RecordStore holds the latest result of each action and what each tag resolved to; latest means the last write
// that completed.
// It also holds each target's history, which is added to rather than replaced, so that concurrent adds all survive,
// and which names no blob, so that it outlives a prune until it goes unused for HistoryRetention.
// Directory implements both in a directory on disk, the one beside the executor's container store,
// and Memory implements both for tests; cachetest.Content and cachetest.Records hold every implementation,
// a remote one included, to one contract.
// Every digest is validated before it names anything; a get verifies the bytes as they are read,
// and a corrupt blob is reported as ErrCorrupt, apart from ErrMissing and from a store that can't be reached.
// A blob that a read finds corrupt is dropped, so that the next put of its content, as PutFile makes, repairs it.
// Trees and records are decoded under a size bound and a structural check: ReadTree accepts only a tree that
// Checkout can write safely.
// Images remain in container storage and may be removed independently of their action records;
// before reusing a result, the scheduler in run has the runner check that its image, output tree and log still exist.
// This package imports no other Vamos package and does not invoke buildah.
//
// # Lifecycle
//
// Directory writers prepare temporary content before publishing individual files.
// This is not a transaction over several records or a reclamation protocol.
// An open Directory holds its lock shared and Prune takes it exclusive, without waiting, so that a prune and
// any other use of the directory, in this process or another, exclude each other; see lock.go.
// ClearResults advances the generation, a count kept in the file "generation" so that it survives a restart,
// which a coordinator reports in its capabilities and checks on submit, since no lock covers a remote client's
// capture.
// CacheEpoch pairs the generation with a random ID made for it the first time any handle asks, which names the tool
// caches workers keep: Directory keeps it in epoch-<generation>/id, written into an epoch-<generation>.tmp-* directory,
// flushed and renamed into place, which a rename onto one already published refuses, so that every handle agrees;
// the generation is read again after, so that an epoch found or made across a prune is never returned. Each handle
// removes earlier generations' epoch directories the first time it flushes the record directory for an epoch, and
// retries until it succeeds; a damaged epoch is left as it is, and gives ErrNoCacheEpoch, until the next prune.
// Operations on the local filesystem, PutFile and Checkout, are functions over a store, not methods of it,
// as is LogRecorder, whose file the caller owns until Save or Discard.
// Checkout and ReplayLog stop between entries when their context ends.
// History adds and PruneHistory hold the history lock, a handle's channel and then a flock on history/lock,
// tried without blocking for a bounded time; reads of history take no lock, since a rename publishes a record whole.
//
// # Changes
//
// Blob, Tree, ActionResult and TagRecord define stored data, each with a Validate;
// Provenance in a result describes the executor, emulation included, and the run that made it;
// it is no part of a key, nor is the result's Trace, which no checker reads, so that a lost trace costs no reuse.
// History, HistoryEntry and History.add in history.go define target history and its budget within MaxHistorySize.
// Stat reads a blob's size from its digest alone, without verifying it.
// Location says where an image's bytes are, in a result and in a tag record's TagInstance, which a resolve
// completes with the image's ID, platform and epoch, so that a later build uses it without resolving the tag;
// an instance written before that is incomplete, and still decodes.
// See ContentStore and RecordStore for the contract, pendingFile for publication and cleanup,
// PutFile for source changes and size limits, and Checkout for path isolation and restoring modes.
// Inspect Directory.Prune, ClearContent and ClearResults together when changing pruning policy.
// Prune returns ErrRelock, which never matches ErrLocked, whenever it leaves the directory without its shared lock,
// after a failed upgrade or after pruning: the handle may no longer be used, and its owner ends the process.
// size.go keeps Directory's running count of what it holds, which every write and removal through it goes through.
package cache
