// Package gitproto is a client for the Git smart HTTP protocol, version 2, restricted to what a
// read-only consumer of one pinned commit needs: capability discovery, ls-refs, and a fetch of a
// single commit (any commit id the server will serve) with a history depth of one.
//
// It speaks HTTP only. It never starts a process, never falls back to protocol version 1, and
// treats every deviation from the protocol as an error that names what was unexpected.
// Packet-line framing comes from github.com/git-lfs/pktline; pack files are decoded with the
// plumbing/format/packfile package of go-git, used as a parsing library only.
package gitproto
