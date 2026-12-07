// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Command yangtree prints YANG modules as RFC 8340 tree diagrams. With
// no -dir it prints the modules built into osvbng-cp, so it works inside
// the CP image where no .yang file exists on disk; with -dir it prints
// any modules on disk (ours, OpenConfig's, BBF's). Everything it does
// lives in internal/yangtree.
package main

import (
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/veesix-networks/osvbng/internal/cp/builtin"
	"github.com/veesix-networks/osvbng/internal/yangtree"
)

func main() {
	dirs := flag.String("dir", "", "comma-separated directories searched recursively for .yang files; empty prints the modules built into osvbng-cp")
	models := flag.String("model", "", "comma-separated modules to print, by module name or file name (aaa.yang, osvbng-aaa); empty prints every module loaded")
	flag.Parse()

	var sources []yangtree.Source
	if *dirs == "" {
		for _, m := range builtin.Modules() {
			sources = append(sources, yangtree.Source{Name: m.Name, Text: m.YANG})
		}
	} else {
		var err error
		if sources, err = yangtree.ReadDirs(strings.Split(*dirs, ",")); err != nil {
			fmt.Fprintln(os.Stderr, "yangtree:", err)
			os.Exit(1)
		}
	}
	var selected []string
	if *models != "" {
		selected = strings.Split(*models, ",")
	}
	if err := yangtree.Render(os.Stdout, sources, selected); err != nil {
		fmt.Fprintln(os.Stderr, "yangtree:", err)
		os.Exit(1)
	}
}
