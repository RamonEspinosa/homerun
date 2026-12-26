//go:build !linux && !darwin

package backend

import (
	"context"

	"github.com/RamonEspinosa/homerun/internal/config"
	"github.com/RamonEspinosa/homerun/internal/runner"
)

// New returns the backend for this system.
func New(Options) runner.Backend {
	return none{"this version cannot start isolated job VMs on this system yet"}
}

func room(config.Paths) error                    { return nil }
func leftovers(config.Paths) ([]string, error)   { return nil, nil }
func running(config.Paths) ([]string, error)     { return nil, nil }
func remove(context.Context, config.Paths) error { return nil }

func clearCaches(config.Paths, string) (bool, error) { return true, nil }
func hasCaches(config.Paths, string) bool            { return false }

func storage() error { return nil }
