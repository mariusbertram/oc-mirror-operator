package imagestate

import (
	"fmt"
	"sort"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Format v3 stores an ImageState normalized: what many entries have in common
// (repositories, the spec entry that produced them) is written once and
// referenced by index, and values equal to their usual default are omitted.
//
// A snapshot is self-contained. Destinations are stored, never recomputed
// from a MirrorTarget's settings: readers such as the cleanup Job do not have
// them, and they may have changed since the images were mirrored.

const (
	snapshotVersion = 3

	digestSeparator     = "@sha256:" // between a source's repository and digest
	destDigestSeparator = ":sha256-" // between a destination's repository and digest tag
	originRefSeparator  = " — "      // between an OriginRef's spec-entry label and its bundles

	stateDefault = "Mirrored" // omitted from snapshots
)

type snapshot struct {
	Version int             `json:"version"`
	Specs   []snapshotSpec  `json:"specs,omitempty"`
	Repos   []snapshotRepo  `json:"repos,omitempty"`
	Entries []snapshotEntry `json:"entries"`
}

// snapshotSpec is the spec entry that produced an image.
type snapshotSpec struct {
	Origin   ImageOrigin `json:"origin,omitempty"`
	EntrySig string      `json:"sig,omitempty"`
	Catalog  string      `json:"catalog,omitempty"`
	Label    string      `json:"label,omitempty"` // OriginRef up to originRefSeparator
}

// snapshotRepo is a source repository (with its tag, if the source has both
// tag and digest) and the destination repository it is mirrored to.
type snapshotRepo struct {
	Source string `json:"source"`
	Dest   string `json:"dest"`
}

type snapshotEntry struct {
	// Either Repo and Digest are set, for the source <repo>@sha256:<digest>
	// mirrored to <repo>:sha256-<digest>, or Source and Dest in full.
	Repo   *int   `json:"repo,omitempty"`
	Digest string `json:"digest,omitempty"`
	Source string `json:"source,omitempty"`
	Dest   string `json:"dest,omitempty"`

	Spec    int    `json:"spec"`
	Bundles string `json:"bundles,omitempty"` // OriginRef after originRefSeparator

	State             *string      `json:"state,omitempty"` // nil = stateDefault
	LastError         string       `json:"lastError,omitempty"`
	RetryCount        int          `json:"retry,omitempty"`
	IsBundleImage     bool         `json:"isBundle,omitempty"`
	PermanentlyFailed bool         `json:"permanentlyFailed,omitempty"`
	NextRetryAt       *metav1.Time `json:"nextRetryAt,omitempty"`
	SignatureVerified bool         `json:"signatureVerified,omitempty"`
	SourceDigest      string       `json:"sourceDigest,omitempty"`
	Architectures     []string     `json:"architectures,omitempty"`
	ArchRetryCount    int          `json:"archRetry,omitempty"`
	ArchNextRetryAt   *metav1.Time `json:"archNextRetryAt,omitempty"`
}

// newSnapshot normalizes state. The result is deterministic: entries are
// sorted by destination and the tables are in the order of first use.
func newSnapshot(state ImageState) *snapshot {
	dests := make([]string, 0, len(state))
	for dest, e := range state {
		if e != nil {
			dests = append(dests, dest)
		}
	}
	sort.Strings(dests)

	s := &snapshot{Version: snapshotVersion, Entries: make([]snapshotEntry, 0, len(dests))}
	specs := map[snapshotSpec]int{}
	repos := map[snapshotRepo]int{}
	for _, dest := range dests {
		e := state[dest]
		label, bundles, _ := strings.Cut(e.OriginRef, originRefSeparator)
		if bundles == "" {
			label = e.OriginRef
		}
		out := snapshotEntry{
			Spec: indexOf(specs, &s.Specs, snapshotSpec{
				Origin: e.Origin, EntrySig: e.EntrySig, Catalog: e.Catalog, Label: label,
			}),
			Bundles:           bundles,
			LastError:         e.LastError,
			RetryCount:        e.RetryCount,
			IsBundleImage:     e.IsBundleImage,
			PermanentlyFailed: e.PermanentlyFailed,
			NextRetryAt:       e.NextRetryAt,
			SignatureVerified: e.SignatureVerified,
			SourceDigest:      e.SourceDigest,
			Architectures:     e.Architectures,
			ArchRetryCount:    e.ArchRetryCount,
			ArchNextRetryAt:   e.ArchNextRetryAt,
		}
		if e.State != stateDefault {
			out.State = &e.State
		}
		if repo, digest, ok := splitDigest(e.Source, dest); ok {
			i := indexOf(repos, &s.Repos, repo)
			out.Repo, out.Digest = &i, digest
		} else {
			out.Source, out.Dest = e.Source, dest
		}
		s.Entries = append(s.Entries, out)
	}
	return s
}

// splitDigest splits a digest source and its destination into repositories
// and digest, if the destination is tagged with that same digest.
func splitDigest(source, dest string) (repo snapshotRepo, digest string, ok bool) {
	src, digest, ok := strings.Cut(source, digestSeparator)
	if !ok || digest == "" {
		return snapshotRepo{}, "", false
	}
	dst, ok := strings.CutSuffix(dest, destDigestSeparator+digest)
	return snapshotRepo{Source: src, Dest: dst}, digest, ok
}

// indexOf returns v's index in table, appending it if it is new.
func indexOf[T comparable](seen map[T]int, table *[]T, v T) int {
	i, ok := seen[v]
	if !ok {
		i = len(*table)
		seen[v] = i
		*table = append(*table, v)
	}
	return i
}

// imageState is the inverse of newSnapshot.
func (s *snapshot) imageState() (ImageState, error) {
	if s.Version != snapshotVersion {
		return nil, fmt.Errorf("unsupported image state version %d, want %d", s.Version, snapshotVersion)
	}
	state := make(ImageState, len(s.Entries))
	for n := range s.Entries {
		in := &s.Entries[n]
		if in.Spec < 0 || in.Spec >= len(s.Specs) {
			return nil, fmt.Errorf("image state entry %d: no spec entry %d", n, in.Spec)
		}
		spec := s.Specs[in.Spec]
		source, dest := in.Source, in.Dest
		if in.Repo != nil {
			if *in.Repo < 0 || *in.Repo >= len(s.Repos) {
				return nil, fmt.Errorf("image state entry %d: no repository %d", n, *in.Repo)
			}
			repo := s.Repos[*in.Repo]
			source = repo.Source + digestSeparator + in.Digest
			dest = repo.Dest + destDigestSeparator + in.Digest
		}
		originRef := spec.Label
		if in.Bundles != "" {
			originRef += originRefSeparator + in.Bundles
		}
		st := stateDefault
		if in.State != nil {
			st = *in.State
		}
		state[dest] = &ImageEntry{
			Source:            source,
			State:             st,
			LastError:         in.LastError,
			RetryCount:        in.RetryCount,
			Origin:            spec.Origin,
			EntrySig:          spec.EntrySig,
			OriginRef:         originRef,
			Catalog:           spec.Catalog,
			IsBundleImage:     in.IsBundleImage,
			PermanentlyFailed: in.PermanentlyFailed,
			NextRetryAt:       in.NextRetryAt,
			SignatureVerified: in.SignatureVerified,
			SourceDigest:      in.SourceDigest,
			Architectures:     in.Architectures,
			ArchRetryCount:    in.ArchRetryCount,
			ArchNextRetryAt:   in.ArchNextRetryAt,
		}
	}
	return state, nil
}
