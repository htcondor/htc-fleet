package main

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// TestDockerfileLinks checks that the image links every program, and only
// those, to htc-ep.
func TestDockerfileLinks(t *testing.T) {
	b, err := os.ReadFile("../../Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?s)for p in (.*?); do`).FindSubmatch(b)
	if m == nil {
		t.Fatal("no list of programs in the Dockerfile")
	}
	linked := strings.Fields(strings.ReplaceAll(string(m[1]), `\`, " "))
	var names []string
	for n := range programs {
		names = append(names, n)
	}
	slices.Sort(names)
	slices.Sort(linked)
	if !slices.Equal(linked, names) {
		t.Errorf("the Dockerfile links %v; htc-ep has %v", linked, names)
	}
}
