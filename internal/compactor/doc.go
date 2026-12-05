// Package compactor merges all sealed segments into one compact_<M>.data with
// only the live records, then swaps the new locations into the KeyDir
// (DD 2.5, ARCHITECTURE §5.5).
package compactor
