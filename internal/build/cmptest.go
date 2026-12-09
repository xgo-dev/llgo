/*
 * Copyright (c) 2024 The XGo Authors (xgo.dev). All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package build

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/xgo-dev/llgo/internal/quoted"
)

func cmpTest(commands commandEnv, dir, pkgPath, llApp string, conf *Config, goFiles ...string) {
	var llgoOut, llgoErr bytes.Buffer
	var llgoRunErr = runApp(commands, conf.RunArgs, dir, &llgoOut, &llgoErr, llApp)

	llgoExpect := formatExpect(llgoOut.Bytes(), llgoErr.Bytes(), llgoRunErr)
	llgoExpectFile := filepath.Join(dir, "llgo.expect")
	if conf.GenExpect {
		if _, err := os.Stat(llgoExpectFile); !errors.Is(err, os.ErrNotExist) {
			fatal(fmt.Errorf("llgo.expect file already exists: %s", llgoExpectFile))
		}
		if err := os.WriteFile(llgoExpectFile, llgoExpect, 0644); err != nil {
			fatal(err)
		}
		return
	}
	if b, err := os.ReadFile(llgoExpectFile); err == nil {
		checkEqual("llgo.expect", llgoExpect, b)
		return
	} else if !errors.Is(err, os.ErrNotExist) {
		fatal(err)
	}

	var goOut, goErr bytes.Buffer
	// Run the reference executable directly: go run appends its own stderr
	// message and returns status 1 when the program exits with a nonzero code.
	tmp, err := os.MkdirTemp("", "llgo-cmptest-")
	if err != nil {
		fatal(err)
	}
	defer os.RemoveAll(tmp)
	goApp := filepath.Join(tmp, "reference.exe")
	goArgs := []string{"build", "-o", goApp}
	if len(goFiles) != 0 {
		goArgs = append(goArgs, goFiles...)
	} else {
		goArgs = append(goArgs, pkgPath)
	}
	var buildOutput bytes.Buffer
	reference, err := cmpTestReferenceEnv(commands, conf.cmpTestGOFLAGS)
	if err != nil {
		fatal(err)
	}
	if err := runApp(reference, nil, dir, &buildOutput, &buildOutput, "go", goArgs...); err != nil {
		fatal(fmt.Errorf("build cmptest reference: %w\n%s", err, buildOutput.Bytes()))
	}
	goRunErr := runApp(commands, conf.RunArgs, dir, &goOut, &goErr, goApp)

	checkEqual("output", llgoOut.Bytes(), goOut.Bytes())
	checkEqual("stderr", llgoErr.Bytes(), goErr.Bytes())
	checkEqualRunErr(llgoRunErr, goRunErr)
}

// The reference build uses the caller's standard GOFLAGS. Leave the environment
// of both executed programs intact so they can observe the same values.
func cmpTestReferenceEnv(commands commandEnv, value string) (commandEnv, error) {
	if !strings.Contains(value, "-llvmpgo") && !strings.Contains(value, "-lto") {
		return commands, nil
	}
	fields, err := quoted.Split(value)
	if err != nil {
		return commands, fmt.Errorf("parse cmptest reference GOFLAGS: %w", err)
	}
	var keep []string
	for _, field := range fields {
		name, _, _ := strings.Cut(strings.TrimLeft(field, "-"), "=")
		switch name {
		case "llvmpgo", "lto", "lto-pass-plugin":
			continue
		}
		// GOFLAGS only accepts dash-prefixed fields. A field containing spaces
		// was originally delimited by a quote absent from the field itself.
		if strings.ContainsAny(field, " \t\n\r") {
			q := "'"
			if strings.Contains(field, q) {
				q = "\""
			}
			field = q + field + q
		}
		keep = append(keep, field)
	}
	if len(keep) == len(fields) {
		return commands, nil
	}
	// A nonempty whitespace value also overrides a persistent GOFLAGS when
	// all the options were for LLGo.
	if commands.environ == nil {
		commands.environ = os.Environ()
	}
	commands.environ = withEnv(commands.environ, "GOFLAGS= "+strings.Join(keep, " "))
	return commands, nil
}

func formatExpect(stdout, stderr []byte, runErr error) []byte {
	var exitCode int
	if runErr != nil {
		if ee, ok := runErr.(*exec.ExitError); ok {
			exitCode = ee.ExitCode()
		} else { // This should never happen, but just in case.
			exitCode = 255
		}
	}
	return []byte(fmt.Sprintf("#stdout\n%s\n#stderr\n%s\n#exit %d\n", stdout, stderr, exitCode))
}

func checkEqualRunErr(llgoRunErr, goRunErr error) {
	if llgoRunErr == nil && goRunErr == nil {
		return
	}
	var llgoExit, goExit *exec.ExitError
	if errors.As(llgoRunErr, &llgoExit) && errors.As(goRunErr, &goExit) &&
		llgoExit.ExitCode() >= 0 && llgoExit.ExitCode() == goExit.ExitCode() {
		return
	}
	fmt.Fprintln(os.Stderr, "=> Exit:", llgoRunErr)
	fmt.Fprintln(os.Stderr, "\n=> Expected Exit:", goRunErr)
	fatal(errors.New("checkEqual: unexpected exit status"))
}

func checkEqual(prompt string, a, expected []byte) {
	if bytes.Equal(a, expected) {
		return
	}

	fmt.Fprintln(os.Stderr, "=> Result of", prompt)
	os.Stderr.Write(a)

	fmt.Fprintln(os.Stderr, "\n=> Expected", prompt)
	os.Stderr.Write(expected)

	fatal(errors.New("checkEqual: unexpected " + prompt))
}

func runApp(commands commandEnv, runArgs []string, dir string, stdout, stderr io.Writer, app string, args ...string) error {
	if len(runArgs) > 0 {
		if len(args) > 0 {
			args = append(args, runArgs...)
		} else {
			args = runArgs
		}
	}
	cmd := exec.Command(app, args...)
	commands.configure(cmd)
	cmd.Dir = dir
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	return cmd.Run()
}

func fatal(err error) {
	log.Panicln(err)
}
