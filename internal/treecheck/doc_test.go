// Package treecheck holds the tests that check the whole checkout: the
// conventions every Go file keeps, and what the committed references may
// carry. They read the tree through reporoot and link none of the code they
// check, except internal/surfaces, whose authored inventory the surfaces
// gate compares with the tree; it imports nothing. So a change anywhere in
// the tree reruns this package alone, not the package a check would
// otherwise sit in. A check of every Go file is a goFileCheck in
// TestEveryGoFile, which parses the tree once for all of them.
package treecheck
