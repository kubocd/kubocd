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
	"io/fs"
	"kubocd/cmd/kubocd/cmd/tgz"
	"kubocd/internal/archiveio"
	"kubocd/internal/kubopackage"
	"kubocd/internal/misc"
	"maps"
	"math"
	"path/filepath"
	"slices"
)

// validateSafePathSegment enforces a single printable ASCII path segment
// (no slashes, control characters, ANSI escapes, or leading dots or hyphens).
func validateSafePathSegment(label, value string) error {
	if err := misc.ValidateSafePathSegment(value); err != nil {
		return fmt.Errorf("invalid %s name: must stay a single segment within its trusted parent: %w", label, err)
	}
	return nil
}

func ExtractPackageCharts(manifest, output misc.RootedDir, status *kubopackage.Status,
	limits ...*archiveio.Limits) error {
	return ExtractPackageChartsForModules(manifest, output, status, nil, limits...)
}

func cumulativeContentBudget(contentSize int64) int64 {
	if contentSize <= math.MaxInt64/4 {
		return contentSize * 4
	}
	return math.MaxInt64
}

func ExtractPackageChartsForModules(manifest, output misc.RootedDir, status *kubopackage.Status,
	allowedModules map[string]bool, limits ...*archiveio.Limits) error {
	if status == nil {
		return nil
	}
	if len(status.ChartByModule) > kubopackage.MaxPackageModules {
		return fmt.Errorf("%w: package status declares %d module charts, exceeding the limit of %d",
			archiveio.ErrLimit, len(status.ChartByModule), kubopackage.MaxPackageModules)
	}
	base := archiveio.Defaults()
	if len(limits) > 0 && limits[0] != nil {
		base = *limits[0]
	}
	if err := base.Validate(); err != nil {
		return err
	}
	var totalStream, remainingStream, totalBudget, remaining, totalEntries, remainingEntries int64
	if !base.Disabled {
		totalStream = cumulativeContentBudget(base.StreamSize)
		remainingStream = totalStream
		totalBudget = cumulativeContentBudget(base.ContentSize)
		remaining = totalBudget
		totalEntries = min(base.Entries*4, 1048576)
		if totalEntries < base.Entries {
			totalEntries = base.Entries
		}
		remainingEntries = totalEntries
	}
	charts, err := output.Child("charts")
	if err != nil {
		return err
	}
	for _, module := range slices.Sorted(maps.Keys(status.ChartByModule)) {
		if allowedModules != nil && !allowedModules[module] {
			continue
		}
		if err := validateSafePathSegment("module", module); err != nil {
			return err
		}
		ref := status.ChartByModule[module]
		if err := validateSafePathSegment("chart", ref.Name); err != nil {
			return err
		}
		if err := validateSafePathSegment("chart version", ref.Version); err != nil {
			return err
		}
		target, err := charts.Child(module)
		if err != nil {
			return err
		}
		perChart := base
		if !base.Disabled {
			if remainingStream <= 0 {
				return fmt.Errorf("%w: cumulative extracted chart stream exceeds %d bytes", archiveio.ErrLimit, totalStream)
			}
			if remaining <= 0 {
				return fmt.Errorf("%w: cumulative extracted chart content exceeds %d bytes", archiveio.ErrLimit, totalBudget)
			}
			if remainingEntries <= 0 {
				return fmt.Errorf("%w: cumulative extracted chart entries exceed %d", archiveio.ErrLimit, totalEntries)
			}
			if remainingStream < perChart.StreamSize {
				perChart.StreamSize = remainingStream
			}
			if remaining < perChart.ContentSize {
				perChart.ContentSize = remaining
			}
			if remainingEntries < perChart.Entries {
				perChart.Entries = remainingEntries
			}
		}
		archive := fmt.Sprintf("%s-%s.tgz", ref.Name, ref.Version)
		fmt.Printf("Create %s\n", target.Path())
		stats, err := tgz.ExtractAllAtWithStats(manifest, archive, target, &perChart)
		if err != nil {
			return err
		}
		if !base.Disabled {
			usedBytes, usedEntries, err := extractedDirStats(target.Path())
			if err != nil {
				return err
			}
			remainingStream -= stats.StreamBytes
			remaining -= max(usedBytes, stats.ContentBytes)
			remainingEntries -= max(usedEntries, stats.Entries)
		}
	}
	return nil
}

func extractedDirStats(dir string) (int64, int64, error) {
	var totalBytes, totalEntries int64
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == dir {
			return nil
		}
		totalEntries++
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		totalBytes += info.Size()
		return nil
	})
	return totalBytes, totalEntries, err
}
