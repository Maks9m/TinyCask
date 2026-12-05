// Package simfs is an in-memory vfs.FS with the deterministic fault model of
// DD 3.3 (ARCHITECTURE §11): FailNth on every FS and File method, torn writes,
// a disk quota, and restarts that keep everything, lose unsynced bytes or keep
// a random prefix of them, undoing directory operations not yet synced.
//
// Tests only: never import it from a non-test file.
package simfs
