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

// Package clean implements the "llgo clean" command.
package clean

import (
	"flag"
	"fmt"
	"os"

	"github.com/xgo-dev/llgo/cmd/internal/base"
	"github.com/xgo-dev/llgo/cmd/internal/flags"
	"github.com/xgo-dev/llgo/internal/build"
	"github.com/xgo-dev/llgo/internal/mockable"
)

var cleanCache bool

// llgo clean
var Cmd = &base.Command{
	UsageLine: "llgo clean [clean flags] [build flags] [packages]",
	Short:     "Remove object files and cached files",
}

func init() {
	Cmd.Run = runCmd
	flags.AddCommonFlags(&Cmd.Flag)
	Cmd.Flag.StringVar(&flags.Tags, "tags", "", "Build tags for packages to clean")
	Cmd.Flag.BoolVar(&cleanCache, "cache", false, "Remove the shared LLGo build cache")
	flags.FinalizeNativeFlags("clean", &Cmd.Flag)
}

func runCmd(cmd *base.Command, args []string) {

	if err := flags.Parse(&cmd.Flag, args); err != nil {
		if err != flag.ErrHelp {
			mockable.Exit(1)
		}
		return
	}

	args = cmd.Flag.Args()
	if cleanCache {
		if err := build.CleanBuildCache(flags.Verbose); err != nil {
			fmt.Fprintln(os.Stderr, err)
			mockable.Exit(1)
			return
		}
		if len(args) == 0 {
			return
		}
	}

	conf := build.NewDefaultConf(0)
	conf.Tags = flags.Tags
	conf.Verbose = flags.Verbose
	conf.GoFlagsParsed = true

	if err := build.Clean(args, conf); err != nil {
		fmt.Fprintln(os.Stderr, err)
		mockable.Exit(1)
	}
}
