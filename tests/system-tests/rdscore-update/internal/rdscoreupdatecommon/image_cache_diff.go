package rdscoreupdatecommon

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

var errImagePinStateUnknown = errors.New("CRI did not report the pin state for every image")

// ImageCacheObservation describes one node's image inventory change around a policy transition.
type ImageCacheObservation struct {
	Cluster              string           `json:"cluster"`
	CGU                  string           `json:"cgu"`
	Policy               string           `json:"policy"`
	Node                 string           `json:"node"`
	Status               string           `json:"status"`
	Confidence           string           `json:"confidence"`
	From                 *time.Time       `json:"snapshot_from,omitempty"`
	PolicyObserved       time.Time        `json:"policy_transition_observed,omitzero"`
	ObservationRecorded  *time.Time       `json:"observation_recorded,omitempty"`
	To                   *time.Time       `json:"snapshot_to,omitempty"`
	TotalBefore          *int             `json:"total_before,omitempty"`
	TotalAfter           *int             `json:"total_after,omitempty"`
	PinnedBefore         *int             `json:"pinned_before,omitempty"`
	PinnedAfter          *int             `json:"pinned_after,omitempty"`
	PinComparisonStatus  string           `json:"pin_comparison_status,omitempty"`
	Added                []cachedImage    `json:"added,omitempty"`
	Removed              []cachedImage    `json:"removed,omitempty"`
	AddedDigests         []string         `json:"added_digests,omitempty"`
	RemovedDigests       []string         `json:"removed_digests,omitempty"`
	PinnedAddedDigests   []string         `json:"pinned_added_digests,omitempty"`
	PinnedRemovedDigests []string         `json:"pinned_removed_digests,omitempty"`
	PinChanges           []imagePinChange `json:"pin_changes,omitempty"`
	SnapshotFile         string           `json:"snapshot_file,omitempty"`
	Error                string           `json:"error,omitempty"`
}

type imagePinChange struct {
	ID     string `json:"id"`
	Before bool   `json:"before"`
	After  bool   `json:"after"`
}

// compareImageSnapshots compares inventories for the same node and fills observation with counts and changes.
// It returns an error if the node changed or either inventory has an unknown pin state.
func compareImageSnapshots(observation *ImageCacheObservation, before, after nodeImageSnapshot) error {
	if before.UID != after.UID {
		return fmt.Errorf("node %q was replaced between image snapshots", before.Node)
	}

	observation.From = &before.CapturedAt
	observation.To = &after.CapturedAt
	beforeTotal, afterTotal := len(before.Images), len(after.Images)
	observation.TotalBefore, observation.TotalAfter = &beforeTotal, &afterTotal

	beforePinned, beforeKnown := countPinnedImages(before.Images)
	afterPinned, afterKnown := countPinnedImages(after.Images)

	if beforeKnown {
		observation.PinnedBefore = &beforePinned
	}

	if afterKnown {
		observation.PinnedAfter = &afterPinned
	}

	compareImageIDs(observation, before.Images, after.Images)
	observation.AddedDigests, observation.RemovedDigests = compareImageDigests(before.Images, after.Images)

	if !beforeKnown || !afterKnown {
		observation.PinComparisonStatus = "unknown"
		observation.PinChanges = nil
		observation.PinnedAddedDigests = nil
		observation.PinnedRemovedDigests = nil

		return errImagePinStateUnknown
	}

	observation.PinComparisonStatus = "observed"
	observation.PinnedAddedDigests, observation.PinnedRemovedDigests =
		compareImageDigests(pinnedImages(before.Images), pinnedImages(after.Images))

	return nil
}

// pinnedImages returns entries explicitly reported as pinned, omitting unpinned and unknown entries.
func pinnedImages(images []cachedImage) []cachedImage {
	var pinned []cachedImage

	for _, image := range images {
		if image.Pinned != nil && *image.Pinned {
			pinned = append(pinned, image)
		}
	}

	return pinned
}

// countPinnedImages counts pinned entries and reports whether every image has a known pin state.
func countPinnedImages(images []cachedImage) (int, bool) {
	count := 0

	for _, image := range images {
		if image.Pinned == nil {
			return count, false
		}

		if *image.Pinned {
			count++
		}
	}

	return count, true
}

// compareImageIDs records added and removed image IDs and pin changes for images present in both inventories.
// It sorts all results to make log and report output deterministic.
func compareImageIDs(observation *ImageCacheObservation, before, after []cachedImage) {
	previous := make(map[string]cachedImage, len(before))
	current := make(map[string]cachedImage, len(after))

	for _, image := range before {
		previous[image.ID] = image
	}

	for _, image := range after {
		current[image.ID] = image

		old, found := previous[image.ID]
		if !found {
			observation.Added = append(observation.Added, image)
		} else if old.Pinned != nil && image.Pinned != nil && *old.Pinned != *image.Pinned {
			observation.PinChanges = append(observation.PinChanges, imagePinChange{
				ID: image.ID, Before: *old.Pinned, After: *image.Pinned,
			})
		}
	}

	for _, image := range before {
		if _, found := current[image.ID]; !found {
			observation.Removed = append(observation.Removed, image)
		}
	}

	slices.SortFunc(observation.Added, func(left, right cachedImage) int { return strings.Compare(left.ID, right.ID) })
	slices.SortFunc(observation.Removed, func(left, right cachedImage) int { return strings.Compare(left.ID, right.ID) })
	slices.SortFunc(observation.PinChanges, func(left, right imagePinChange) int {
		return strings.Compare(left.ID, right.ID)
	})
}

// compareImageDigests returns normalized repository digests added and removed between inventories.
// Repository names are omitted so the same digest in multiple mirrors is counted once.
func compareImageDigests(before, after []cachedImage) ([]string, []string) {
	previous := imageDigests(before)
	current := imageDigests(after)

	var added, removed []string

	for digest := range current {
		if !previous[digest] {
			added = append(added, digest)
		}
	}

	for digest := range previous {
		if !current[digest] {
			removed = append(removed, digest)
		}
	}

	slices.Sort(added)
	slices.Sort(removed)

	return added, removed
}

// imageDigests returns the distinct digest portions of image repository references.
func imageDigests(images []cachedImage) map[string]bool {
	digests := make(map[string]bool)

	for _, image := range images {
		for _, reference := range image.RepoDigests {
			_, digest, found := strings.Cut(reference, "@")
			if found && digest != "" {
				digests[digest] = true
			}
		}
	}

	return digests
}

// hasPinnedImageChanges reports whether an observation adds, removes, pins, or unpins a known pinned image.
func hasPinnedImageChanges(observation ImageCacheObservation) bool {
	if len(observation.PinChanges) > 0 || len(observation.PinnedAddedDigests) > 0 ||
		len(observation.PinnedRemovedDigests) > 0 {
		return true
	}

	for _, images := range [][]cachedImage{observation.Added, observation.Removed} {
		for _, image := range images {
			if image.Pinned != nil && *image.Pinned {
				return true
			}
		}
	}

	return false
}

// countPinChanges returns the number of existing images newly pinned and newly unpinned.
func countPinChanges(changes []imagePinChange) (int, int) {
	var pinned, unpinned int

	for _, change := range changes {
		if change.After {
			pinned++
		} else {
			unpinned++
		}
	}

	return pinned, unpinned
}
