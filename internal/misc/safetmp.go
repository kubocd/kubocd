/*
Copyright 2025 Kubotal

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
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

func SafeEnsureEmpty(loc string) error {
	err := SafeRemove(loc)
	if err != nil {
		return err
	}
	err = ensureLocation(loc)
	if err != nil {
		return err
	}
	err = setTransientFlag(loc)
	if err != nil {
		return err
	}
	return nil
}

var transientFlag = ".transient"

func normalizeLocalDirTarget(loc string) (string, error) {
	if loc == "" {
		return "", fmt.Errorf("empty directory path")
	}
	if !hasNoPostSegmentParentTraversal(loc) {
		return "", pathBoundary(loc)
	}
	return filepath.Clean(loc), nil
}

// ensureLocation() ensure folder exists and is empty
func ensureLocation(loc string) error {
	cleanLoc, err := normalizeLocalDirTarget(loc)
	if err != nil {
		return err
	}
	info, err := os.Lstat(cleanLoc)
	if err != nil {
		if os.IsNotExist(err) {
			return os.MkdirAll(cleanLoc, 0o700)
		}
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s is a symlink, not a folder", loc)
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is a file, not a folder", loc)
	}
	f, err := os.Open(cleanLoc)
	if err != nil {
		return err
	}
	defer func() {
		_ = f.Close()
	}()
	_, err = f.Readdir(1)
	if err == io.EOF {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("folder %s is not empty", loc)
}

func SafeRemove(loc string) error {
	cleanLoc, err := normalizeLocalDirTarget(loc)
	if err != nil {
		return err
	}
	info, err := os.Lstat(cleanLoc)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("unable to remove %s: target is not a real directory", loc)
	}
	flag := filepath.Join(cleanLoc, transientFlag)
	flagInfo, err := os.Lstat(flag)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("unable to remove %s. Missing %s flag", loc, transientFlag)
		}
		return err
	}
	if !flagInfo.Mode().IsRegular() {
		return fmt.Errorf("unable to remove %s. %s flag is not a regular file", loc, transientFlag)
	}
	return os.RemoveAll(cleanLoc)
}

func setTransientFlag(loc string) error {
	cleanLoc, err := normalizeLocalDirTarget(loc)
	if err != nil {
		return err
	}
	flag := filepath.Join(cleanLoc, transientFlag)
	if info, err := os.Lstat(flag); err == nil && !info.Mode().IsRegular() {
		return fmt.Errorf("transient flag %s is not a regular file", flag)
	}
	f, err := os.OpenFile(flag, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	return f.Close()
}

func checkNoSymlinkSegments(parent RootedDir, name string) (string, error) {
	if name == "" || filepath.Clean(name) == "." {
		return "", fmt.Errorf("refusing to clean the trusted parent directory")
	}
	for _, seg := range strings.Split(filepath.ToSlash(name), "/") {
		if seg == ".." {
			return "", pathBoundary(name)
		}
	}
	if !filepath.IsLocal(name) {
		return "", pathBoundary(name)
	}
	cleanName := filepath.Clean(name)
	current := parent.Rel
	for _, seg := range strings.Split(filepath.ToSlash(cleanName), "/") {
		if seg == "" || seg == "." {
			continue
		}
		current = joinPathComponents(current, seg)
		info, err := parent.Root.Lstat(current)
		if os.IsNotExist(err) {
			break
		}
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("refusing to traverse symlink directory %q", name)
		}
	}
	return cleanName, nil
}

func SafeRemoveAt(parent RootedDir, name string) error {
	cleanName, err := checkNoSymlinkSegments(parent, name)
	if err != nil {
		return err
	}
	if _, err := parent.checked(filepath.Dir(cleanName)); err != nil {
		return err
	}
	info, err := parent.Root.Lstat(joinPathComponents(parent.Rel, cleanName))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to clean symlink directory %q", name)
	}
	child, err := parent.Child(cleanName)
	if err != nil {
		return err
	}
	parentInfo, err := parent.Root.Stat(parent.Rel)
	if err != nil {
		return err
	}
	targetInfo, err := parent.Root.Stat(child.Rel)
	if err != nil {
		return err
	}
	if os.SameFile(targetInfo, parentInfo) {
		return fmt.Errorf("refusing to clean the trusted parent directory")
	}
	marker := filepath.Join(child.Rel, transientFlag)
	info, err = parent.Root.Lstat(marker)
	if os.IsNotExist(err) {
		return fmt.Errorf("unable to remove %s. Missing %s flag", name, transientFlag)
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("transient marker %q is not a regular file", marker)
	}
	return parent.Root.RemoveAll(child.Rel)
}

func SafeEnsureEmptyAt(parent RootedDir, name string) error {
	cleanName, err := checkNoSymlinkSegments(parent, name)
	if err != nil {
		return err
	}
	if err := SafeRemoveAt(parent, cleanName); err != nil {
		return err
	}
	child, err := parent.Child(cleanName)
	if err != nil {
		return err
	}
	if err := child.MkdirAll(".", 0o700); err != nil {
		return err
	}
	f, err := child.Create(transientFlag)
	if err != nil {
		return err
	}
	return f.Close()
}
