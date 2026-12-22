package core

import (
	// Register built-in L2 drivers for core package integration tests only.
	// Production code in internal/core does not import concrete L2 drivers.
	_ "github.com/lagrangian-dev/lagrangian/internal/app"
)
