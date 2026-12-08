//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package cliagentstudio

import (
	"embed"
	"io/fs"
)

//go:embed all:web/dist
var embeddedWebFS embed.FS

// WebDistFS returns the embedded production Vite SPA filesystem.
func WebDistFS() (fs.FS, error) {
	return fs.Sub(embeddedWebFS, "web/dist")
}
