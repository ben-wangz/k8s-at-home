package main

import (
	"flag"
	"fmt"
	"os"

	upstream "github.com/ben-wangz/registry-hub-tests/features/upstream-auth-transport"
	"github.com/ben-wangz/registry-hub-tests/internal/fixtureimage"
	"github.com/ben-wangz/registry-hub-tests/internal/statefixture"
)

func main() {
	kind := flag.String("kind", "", "upstream or state")
	root := flag.String("repo", "", "repository root")
	dir := flag.String("output", "", "optional build context directory")
	flag.Parse()
	var tag string
	var err error
	switch *kind {
	case "upstream":
		tag, err = upstream.ProxyBuildContext(*root, *dir, fixtureimage.Platform())
	case "state":
		tag, err = statefixture.BuildContext(*root, *dir, fixtureimage.Platform())
	default:
		err = fmt.Errorf("expected -kind upstream or state")
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println(tag)
}
