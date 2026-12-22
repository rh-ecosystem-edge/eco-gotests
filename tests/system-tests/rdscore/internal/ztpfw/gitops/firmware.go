package gitops

import (
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/transform"
)

// FirmwareApplyMessage identifies the suite's values-flip commit in site Git history.
func FirmwareApplyMessage(values map[string]string) string {
	return "ztpfw apply: set " + strings.Join(slices.Sorted(maps.Keys(values)), ", ") + " to their applied values"
}

// OriginalFirmwareValues finds the latest unreverted suite apply for this worker, ignoring
// intervening ordinary edits. After a Git rollback, read the selected keys at the supplied
// pre-apply SHA instead. Neither lookup may cross a different worker or a later suite revert.
//
//nolint:gocognit,funlen // history walk with an explicit failure for every ambiguous case
func (s *SiteRepo) OriginalFirmwareValues(
	name, worker, preApplySHA string, recoveryKeys map[string]string,
) (map[string]string, error) {
	if preApplySHA != "" && !plumbing.IsHash(preApplySHA) {
		return nil, fmt.Errorf("expected a full pre-apply commit SHA, got %q", preApplySHA)
	}

	recoveryHash := plumbing.NewHash(preApplySHA)

	head, err := s.Repository.Head()
	if err != nil {
		return nil, err
	}

	commit, err := s.Repository.CommitObject(head.Hash())
	if err != nil {
		return nil, err
	}

	filePath := path.Join(s.SiteDir, name)

	after, err := commit.File(filePath)
	if err != nil {
		return nil, err
	}

	current, err := readWorkerSettings(after, worker)
	if err != nil {
		return nil, err
	}

	for {
		if preApplySHA != "" && commit.Hash == recoveryHash {
			return selectRecoveryKeys(current, recoveryKeys)
		}

		if commit.NumParents() == 0 {
			break
		}

		parent, err := commit.Parent(0)
		if err != nil {
			return nil, err
		}

		before, err := parent.File(filePath)
		if err != nil {
			return nil, fmt.Errorf("no pre-apply version of %s at %s: %w", filePath, parent.Hash, err)
		}

		if before.Hash == after.Hash {
			commit = parent

			continue
		}

		if commit.NumParents() != 1 {
			return nil, fmt.Errorf("ambiguous firmware history: merge %s changed %s", commit.Hash, filePath)
		}

		if strings.HasPrefix(commit.Message, "ztpfw revert:") {
			return nil, fmt.Errorf("firmware apply for %s has already been reverted by %s", worker, commit.Hash)
		}

		previous, err := readWorkerSettings(before, worker)
		if err != nil {
			return nil, err
		}

		if strings.HasPrefix(commit.Message, "ztpfw apply: set ") {
			if preApplySHA != "" {
				return nil, fmt.Errorf("found a newer firmware apply at %s before recovery revision %s", commit.Hash, preApplySHA)
			}

			values, err := transform.OriginalFirmwareValues(previous, current)
			if err != nil {
				return nil, err
			}

			if strings.TrimSpace(commit.Message) != FirmwareApplyMessage(values) {
				return nil, fmt.Errorf("changed firmware settings do not match apply commit %s", commit.Hash)
			}

			return values, nil
		}

		// Continue with the parent version, so later edits are never part of the apply diff.
		commit, after, current = parent, before, previous
	}

	if preApplySHA != "" {
		return nil, fmt.Errorf("pre-apply revision %s not found in the history of %s", preApplySHA, filePath)
	}

	return nil, fmt.Errorf("no firmware apply found for %s; run apply first", filePath)
}

func readWorkerSettings(file *object.File, worker string) (map[string]string, error) {
	content, err := file.Contents()
	if err != nil {
		return nil, err
	}

	return transform.FirmwareSettings(content, worker, "")
}

func selectRecoveryKeys(settings, keys map[string]string) (map[string]string, error) {
	values := make(map[string]string, len(keys))
	for key := range keys {
		value, ok := settings[key]
		if !ok {
			return nil, fmt.Errorf("pre-apply Git template has no value for %s", key)
		}

		values[key] = value
	}

	return values, nil
}
