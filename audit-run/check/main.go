package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"primeradiant.com/evener/internal/devtool/inputaudit"
)

func main() {
	ctx := context.Background()
	a, err := inputaudit.New(ctx, os.Args[2], "/dev/shm")
	if err != nil {
		panic(err)
	}
	switch os.Args[1] {
	case "whole":
		fmt.Println(a.Whole())
	case "compiled": // packages on stdin
		in := bufio.NewScanner(os.Stdin)
		n, pairs := 0, 0
		for in.Scan() {
			pkg := in.Text()
			for _, race := range []bool{false, true} {
				files, err := a.CompiledAll(ctx, pkg, race)
				if err != nil {
					fmt.Println("ERR", pkg, err)
					continue
				}
				n++
				for _, f := range files {
					pairs++
					if s := a.Skipped(pkg, f); len(s) > 0 {
						fmt.Println("LANEMISS", pkg, f, s)
					}
					if !a.Reaches(pkg, f) {
						fmt.Println("PKGMISS", pkg, f)
					}
				}
			}
		}
		fmt.Println("runs", n, "pairs", pairs)
	case "check": // observations JSON files as args: print per (pkg,test,file) both levels
		in := bufio.NewReaderSize(os.Stdin, 1<<20)
		dec := json.NewDecoder(in)
		for dec.More() {
			var o inputaudit.Observation
			if err := dec.Decode(&o); err != nil {
				panic(err)
			}
			if o.Lane != "" {
				continue
			}
			for name, how := range o.Repo {
				for _, f := range a.Changes(name, how) {
					if s := a.Skipped(o.Package, f); len(s) > 0 {
						fmt.Printf("LANEMISS\t%s\t%s\t%s\t%s\t%s\n", o.Package, o.Test, f, how, strings.Join(s, ","))
					}
					if !a.Reaches(o.Package, f) {
						fmt.Printf("PKGMISS\t%s\t%s\t%s\t%s\t\n", o.Package, o.Test, f, how)
					}
				}
			}
		}
	}
}
