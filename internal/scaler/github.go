package scaler

import (
	"context"
	"errors"

	"github.com/actions/scaleset"
)

// ScaleSet implements GitHub for one runner scale set.
type ScaleSet struct {
	Client *scaleset.Client
	ID     int
}

func (g ScaleSet) Register(ctx context.Context, name string) (int64, string, error) {
	jit, err := g.Client.GenerateJitRunnerConfig(ctx, &scaleset.RunnerScaleSetJitRunnerSetting{Name: name}, g.ID)
	if err != nil {
		return 0, "", err
	}
	if jit == nil || jit.Runner == nil || jit.EncodedJITConfig == "" {
		return 0, "", errors.New("GitHub returned an incomplete JIT config")
	}
	return int64(jit.Runner.ID), jit.EncodedJITConfig, nil
}

func (g ScaleSet) Unregister(ctx context.Context, name string, id int64) error {
	if id == 0 {
		runner, err := g.Client.GetRunnerByName(ctx, name)
		if err != nil || runner == nil {
			return err
		}
		id = int64(runner.ID)
	}
	err := g.Client.RemoveRunner(ctx, id)
	if errors.Is(err, scaleset.RunnerNotFoundError) || errors.Is(err, scaleset.NotFoundError) {
		return nil
	}
	return err
}
