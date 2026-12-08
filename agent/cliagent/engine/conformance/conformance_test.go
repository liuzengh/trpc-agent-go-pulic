//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package conformance_test

import (
	"os"
	"testing"

	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine"
	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine/conformance"
)

func TestMain(m *testing.M) {
	conformance.MaybeRunFakeCLI()
	os.Exit(m.Run())
}

func TestFakeDriverConformanceSuite(t *testing.T) {
	conformance.RunSuite(t, conformance.SuiteConfig{
		NewDriver: func(_ *testing.T) engine.Driver {
			return conformance.NewFakeDriver(conformance.FakeDriverConfig{})
		},
		NewNoSteerNowDriver: func(_ *testing.T) engine.Driver {
			caps := conformance.NewFakeDriver(conformance.FakeDriverConfig{}).Descriptor().Capabilities
			caps.Turn.PriorityNow = false
			return conformance.NewFakeDriver(conformance.FakeDriverConfig{
				Capabilities: &caps,
			})
		},
		NewHangStartupDriver: func(_ *testing.T) engine.Driver {
			return conformance.NewFakeDriver(conformance.FakeDriverConfig{
				StartupScenario: "hang_init",
			})
		},
	})
}
