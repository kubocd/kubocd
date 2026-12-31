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

package misc

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

type ChartSource struct {
	Root    *os.Root
	SkipGit bool
	prefix  string
}

func OpenChartSource(dir string, allowExternal bool) (*ChartSource, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	rootDir, prefix := abs, "."
	if allowExternal {
		rootDir = filepath.VolumeName(abs) + string(filepath.Separator)
		prefix, err = filepath.Rel(rootDir, abs)
		if err != nil {
			return nil, err
		}
	}
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return nil, err
	}
	return &ChartSource{Root: root, prefix: prefix}, nil
}

func (s *ChartSource) Close() error { return s.Root.Close() }

func (s *ChartSource) Resolve(name string) (string, os.FileInfo, error) {
	if name == "" || filepath.IsAbs(name) {
		return "", nil, fmt.Errorf("chart source path %q is outside its trusted root", name)
	}
	return s.resolve(joinPathComponents(s.prefix, name), name, 0)
}

func (s *ChartSource) resolve(name, display string, links int) (string, os.FileInfo, error) {
	if name == "" || filepath.IsAbs(name) {
		return "", nil, fmt.Errorf("chart source path %q is outside its trusted root", display)
	}
	if links > 255 {
		return "", nil, fmt.Errorf("chart source link %q is dangling or cyclic", display)
	}
	parts := strings.Split(name, string(filepath.Separator))
	current := "."
	var info os.FileInfo
	for i, part := range parts {
		if part == "" || part == "." {
			continue
		}
		if s.SkipGit && strings.EqualFold(part, ".git") {
			return "", nil, fmt.Errorf("chart source path %q references .git metadata which is not allowed", display)
		}
		if part == ".." && current == "." {
			return "", nil, fmt.Errorf("chart source path %q is outside its trusted root", display)
		}
		next := joinPathComponents(current, part)
		var err error
		info, err = s.Root.Lstat(next)
		if err != nil {
			if links > 0 && errors.Is(err, os.ErrNotExist) {
				return "", nil, fmt.Errorf("chart source link %q is dangling or cyclic", display)
			}
			return "", nil, err
		}
		current = filepath.Clean(next)
		if info.Mode()&os.ModeSymlink == 0 {
			continue
		}
		target, err := s.Root.Readlink(current)
		if err != nil {
			return "", nil, err
		}
		if filepath.IsAbs(target) {
			var ok bool
			target, ok = rootLinkTarget(s.Root.Name(), target)
			if !ok {
				return "", nil, fmt.Errorf("chart source path %q is outside its trusted root", display)
			}
		} else {
			target = joinPathComponents(filepath.Dir(current), target)
		}
		return s.resolve(joinPathComponents(append([]string{target}, parts[i+1:]...)...), display, links+1)
	}
	if info == nil {
		var err error
		info, err = s.Root.Lstat(current)
		if err != nil {
			return "", nil, err
		}
	}
	return current, info, nil
}

func (s *ChartSource) OpenRegular(name string) (*os.File, error) {
	resolved, info, err := s.Resolve(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("chart source path %q is not a regular file or directory", name)
	}
	f, err := s.Root.Open(resolved)
	if err != nil {
		return nil, err
	}
	info, err = f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = f.Close()
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("chart source path %q is not a regular file or directory", name)
	}
	return f, nil
}

var (
	// ErrCopyTreeEntriesLimit reports that CopyTreeWithLimits exceeded MaxEntries.
	ErrCopyTreeEntriesLimit = errors.New("chart source entries exceed limit")
	// ErrCopyTreeBytesLimit reports that CopyTreeWithLimits exceeded MaxBytes.
	ErrCopyTreeBytesLimit = errors.New("chart source content size exceeds limit")
)

// CopyTreeLimits bounds materialized entries and copied bytes across one or
// more ChartSource copy operations (for example against internal symlink DAGs).
// Zero fields disable the corresponding check.
type CopyTreeLimits struct {
	MaxEntries int64
	MaxBytes   int64
}

// CopyTreeTracker tracks cumulative entries and copied bytes across multiple
// CopyTreeWithTracker calls sharing one staging budget.
type CopyTreeTracker struct {
	Limits  CopyTreeLimits
	Entries int64
	Bytes   int64
}

func (t *CopyTreeTracker) chargeEntry() error {
	if t == nil {
		return nil
	}
	t.Entries++
	if t.Limits.MaxEntries > 0 && t.Entries > t.Limits.MaxEntries {
		return fmt.Errorf("%w (%d)", ErrCopyTreeEntriesLimit, t.Limits.MaxEntries)
	}
	return nil
}

func (s *ChartSource) CopyTree(name string, dst *os.Root, target string, preserveLinks bool) error {
	return s.copyTree(name, "", dst, target, target, preserveLinks, nil, nil)
}

func (s *ChartSource) CopyTreeWithTracker(
	name string, dst *os.Root, target string, preserveLinks bool, tracker *CopyTreeTracker,
) error {
	return s.copyTree(name, "", dst, target, target, preserveLinks, nil, tracker)
}

func isConfinedRelativeLink(rootTarget, target, link string) bool {
	if filepath.IsAbs(link) {
		return false
	}
	relTarget, err := filepath.Rel(rootTarget, target)
	if err != nil || !filepath.IsLocal(relTarget) {
		return false
	}
	return filepath.IsLocal(filepath.Clean(filepath.Join(filepath.Dir(relTarget), link)))
}

func hasNoPostSegmentParentTraversal(link string) bool {
	seenNormalSegment := false
	for _, seg := range strings.Split(filepath.ToSlash(link), "/") {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			if seenNormalSegment {
				return false
			}
			continue
		}
		seenNormalSegment = true
	}
	return true
}

func isSafePreservedSymlink(rootResolved, resolved, rootTarget, target, link string) bool {
	if !isConfinedRelativeLink(rootTarget, target, link) || !hasNoPostSegmentParentTraversal(link) {
		return false
	}
	relResolved, err := filepath.Rel(rootResolved, resolved)
	return err == nil && filepath.IsLocal(relResolved)
}

func (s *ChartSource) copyTree(
	name, rootResolved string,
	dst *os.Root,
	rootTarget, target string,
	preserveLinks bool,
	active []os.FileInfo,
	tracker *CopyTreeTracker,
) error {
	resolved, info, err := s.Resolve(name)
	if err != nil {
		return err
	}
	if len(active) == 0 {
		rootResolved = resolved
	}
	if !info.IsDir() && !info.Mode().IsRegular() {
		return fmt.Errorf("chart source path %q is not a regular file or directory", name)
	}
	if err := tracker.chargeEntry(); err != nil {
		return err
	}
	if info.IsDir() {
		for _, ancestor := range active {
			if os.SameFile(ancestor, info) {
				return fmt.Errorf("chart source link %q is dangling or cyclic", name)
			}
		}
	}
	if preserveLinks && len(active) > 0 && filepath.Clean(name) != "." {
		parentResolved, _, perr := s.Resolve(filepath.Dir(name))
		if perr != nil {
			return perr
		}
		entryInParent := filepath.Join(parentResolved, filepath.Base(name))
		linkInfo, err := s.Root.Lstat(entryInParent)
		if err != nil {
			return err
		}
		if linkInfo.Mode()&os.ModeSymlink != 0 {
			link, err := s.Root.Readlink(entryInParent)
			if err != nil {
				return err
			}
			// Only emit a symlink into dst when its POSIX-resolved target stays inside rootResolved,
			// its lexical target stays inside rootTarget, and it cannot bounce through an intermediate
			// symlink followed by '..'; otherwise materialize the validated resolved target directly.
			if isSafePreservedSymlink(rootResolved, resolved, rootTarget, target, link) {
				return dst.Symlink(link, target)
			}
		}
	}
	if !info.IsDir() {
		return s.copyFile(name, dst, target, info.Mode().Perm(), tracker)
	}
	active = append(active, info)
	if err := dst.MkdirAll(target, 0700); err != nil {
		return err
	}
	dir, err := s.Root.Open(resolved)
	if err != nil {
		return err
	}
	entries, readErr := dir.ReadDir(-1)
	if err := errors.Join(readErr, dir.Close()); err != nil {
		return err
	}
	for _, entry := range entries {
		if s.SkipGit && strings.EqualFold(entry.Name(), ".git") {
			continue
		}
		if err := s.copyTree(filepath.Join(name, entry.Name()), rootResolved, dst, rootTarget,
			filepath.Join(target, entry.Name()), preserveLinks, active, tracker); err != nil {
			return err
		}
	}
	return nil
}

func (s *ChartSource) copyFile(name string, dst *os.Root, target string, mode os.FileMode, tracker *CopyTreeTracker) error {
	in, err := s.OpenRegular(name)
	if err != nil {
		return err
	}
	out, err := dst.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return errors.Join(err, in.Close())
	}
	if tracker != nil && tracker.Limits.MaxBytes > 0 {
		remaining := tracker.Limits.MaxBytes - tracker.Bytes
		if remaining < 0 {
			remaining = 0
		}
		n, copyErr := io.Copy(out, io.LimitReader(in, remaining+1))
		closeErr := errors.Join(out.Close(), in.Close())
		if copyErr != nil {
			_ = dst.Remove(target)
			return errors.Join(copyErr, closeErr)
		}
		if n > remaining {
			_ = dst.Remove(target)
			return fmt.Errorf("%w (%d bytes)", ErrCopyTreeBytesLimit, tracker.Limits.MaxBytes)
		}
		tracker.Bytes += n
		return closeErr
	}
	_, err = io.Copy(out, in)
	return errors.Join(err, out.Close(), in.Close())
}

// Joining must preserve .. until the preceding symlink components have been resolved.
func joinPathComponents(parts ...string) string {
	return strings.Join(parts, string(filepath.Separator))
}

func rootLinkTarget(root, target string) (string, bool) {
	root = filepath.Clean(root)
	if target == root {
		return ".", true
	}
	prefix := strings.TrimSuffix(root, string(filepath.Separator)) + string(filepath.Separator)
	if !strings.HasPrefix(target, prefix) {
		return "", false
	}
	rel := strings.TrimLeft(strings.TrimPrefix(target, prefix), string(filepath.Separator))
	if rel == "" {
		return ".", true
	}
	return rel, true
}
