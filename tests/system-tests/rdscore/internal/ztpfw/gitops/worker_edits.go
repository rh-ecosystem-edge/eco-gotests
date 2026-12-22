package gitops

import (
	"fmt"

	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/ztpfw/transform"
)

// WorkerEdits contains the exact Git manifest for each verified scale commit.
type WorkerEdits struct {
	Annotated, BMHPruned, InfraEnvPruned, Removed, Restored string
}

// PlanWorkerCycle builds the scale edits twice: once on Git source (what will
// be pushed), and independently on the rendered baseline (what should result).
// Only return publishable edits after all stages pass the full application render.
func (g *RenderGuard) PlanWorkerCycle(source, firmware string, pruneInfra bool) (WorkerEdits, error) {
	edits, err := g.workerEdits(source, pruneInfra)
	if err != nil {
		return WorkerEdits{}, fmt.Errorf("plan Git worker edits: %w", err)
	}

	want, err := g.workerEdits(g.Manifest(), pruneInfra)
	if err != nil {
		return WorkerEdits{}, fmt.Errorf("plan rendered worker edits: %w", err)
	}

	for _, step := range []struct{ name, source, expected string }{
		{"annotate worker", edits.Annotated, want.Annotated},
		{"prune worker BMH", edits.BMHPruned, want.BMHPruned},
		{"prune worker InfraEnv", edits.InfraEnvPruned, want.InfraEnvPruned},
		{"remove worker", edits.Removed, want.Removed},
		{"re-add worker", edits.Restored, want.Restored},
	} {
		if step.source == "" {
			continue
		}

		if err := g.check(step.name, step.source, step.expected, firmware); err != nil {
			return WorkerEdits{}, err
		}
	}

	return edits, nil
}

func (g *RenderGuard) workerEdits(content string, pruneInfra bool) (WorkerEdits, error) {
	var edits WorkerEdits

	saved, err := transform.ExtractWorkerBlock(content, g.worker)
	if err != nil {
		return edits, err
	}

	edits.Annotated, err = transform.PrepAnnotate(content, g.worker)
	if err != nil {
		return edits, err
	}

	edits.BMHPruned, err = transform.PrepPrune(edits.Annotated, g.worker)
	if err != nil {
		return edits, err
	}

	last := edits.BMHPruned
	if pruneInfra {
		edits.InfraEnvPruned, err = transform.PrepInfraEnvPrune(last, g.worker)
		if err != nil {
			return edits, err
		}

		last = edits.InfraEnvPruned
	}

	edits.Removed, err = transform.RemoveWorkerBlock(last, g.worker)
	if err != nil {
		return edits, err
	}

	restored, err := transform.ReAddWorkerBlock(edits.Removed, saved, g.worker)
	if err != nil {
		return edits, err
	}

	edits.Restored, err = transform.EnsureFirmwareReference(restored, g.worker, g.spoke)

	return edits, err
}
