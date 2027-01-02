/*
Copyright 2026 Kubotal

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package cmn

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ResolveWorkDir returns a 0700 working directory and its cleanup function.
// When explicit is empty, a fresh temporary directory is created and removed by cleanup.
// When explicit is non-empty, a leading "~/" expands via the user's home directory,
// the directory is ensured to exist with mode 0700, and cleanup is a no-op.
func ResolveWorkDir(explicit string) (string, func(), error) {
	noop := func() {}
	if explicit == "" {
		dir, err := os.MkdirTemp("", "kubocd-work-*")
		if err != nil {
			return "", noop, fmt.Errorf("create temporary working directory: %w", err)
		}
		return dir, func() { _ = os.RemoveAll(dir) }, nil
	}
	resolved := explicit
	if rest, ok := strings.CutPrefix(explicit, "~/"); ok {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", noop, fmt.Errorf("unable to determine home directory for %q: %w", explicit, err)
		}
		resolved = filepath.Join(home, rest)
	}
	if err := os.MkdirAll(resolved, 0o700); err != nil {
		return "", noop, fmt.Errorf("prepare working directory %q: %w", resolved, err)
	}
	return resolved, noop, nil
}
