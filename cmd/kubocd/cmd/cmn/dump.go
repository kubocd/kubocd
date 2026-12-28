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

package cmn

import (
	"fmt"
	"kubocd/internal/misc"
	"os"
	"path"
)

func Dump(output string, fileName string, ap interface{}) {
	if err := DumpErr(output, fileName, ap); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "ERROR: %s\n", err.Error())
		os.Exit(1)
	}
}

func DumpErr(output string, fileName string, ap interface{}) error {
	var out string
	if fileName != "" {
		out = fmt.Sprintf("# ====================================  %s:\n---\n%s\n", fileName, misc.Any2Yaml(ap))
	} else {
		out = fmt.Sprintf("---\n%s\n", misc.Any2Yaml(ap))
	}
	if output != "" {
		target := path.Join(output, fileName)
		if err := os.WriteFile(target, []byte(out), 0o600); err != nil {
			return err
		}
		fmt.Printf("Create %s\n", target)
	} else {
		fmt.Print(out)
	}
	return nil
}

func DumpAppend(target misc.RootedDir, fileName string, ap interface{}) error {
	out := fmt.Sprintf("---\n%s\n", misc.Any2Yaml(ap))
	return target.AppendFile(fileName, []byte(out))
}

func DumpTxt(output string, fileName string, txt string) {
	if err := DumpTxtErr(output, fileName, txt); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "ERROR: %s\n", err.Error())
		os.Exit(1)
	}
}

func DumpTxtErr(output string, fileName string, txt string) error {
	var out string
	if fileName != "" {
		out = fmt.Sprintf("# ====================================  %s:\n%s\n", fileName, txt)
	} else {
		out = fmt.Sprintf("---\n%s\n", txt)
	}
	if output != "" {
		target := path.Join(output, fileName)
		if err := os.WriteFile(target, []byte(out), 0o600); err != nil {
			return err
		}
		fmt.Printf("Create %s\n", target)
	} else {
		fmt.Print(out)
	}
	return nil
}
