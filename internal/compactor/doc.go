// Package compactor merges a window of adjacent sealed data files (every
// sealed file for a full merge) into one compact_<Lo>_<Hi>_<M>.data with
// only the live records, then swaps the new locations into the KeyDir
// (DD 2.5, ARCHITECTURE §5.5).
package compactor
