package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"agent-overflow/internal/atomicfile"
)

const defaultQueryOutputBytes = 64 << 10

type queryOutputBudget struct {
	maxBytes int64
	full     bool
	file     string
}

func (e *env) bindQueryOutputBudget(flags *flag.FlagSet) *queryOutputBudget {
	budget := &queryOutputBudget{maxBytes: defaultQueryOutputBytes}
	flags.Int64Var(&budget.maxBytes, "max-bytes", budget.maxBytes, "refuse JSON output larger than this (use --full or --file for complete output)")
	flags.BoolVar(&budget.full, "full", false, "allow the complete query result on stdout")
	flags.StringVar(&budget.file, "file", "", "write the complete query result to this file")
	flags.StringVar(&budget.file, "out", "", "alias for --file")
	return budget
}

func (e *env) writeQueryJSON(raw json.RawMessage, budget *queryOutputBudget) error {
	if budget == nil {
		return e.writeRawJSON(raw)
	}
	if budget.maxBytes < 1 && !budget.full && budget.file == "" {
		return usagef("--max-bytes must be positive (or use --full / --file)")
	}
	if budget.file != "" {
		if err := atomicfile.Write(budget.file, append(indentJSON(raw), '\n')); err != nil {
			return fmt.Errorf("write query result %s: %w", budget.file, err)
		}
		if e.jsonOutput() {
			return e.writeJSON(map[string]any{"file": budget.file, "bytes": len(raw), "full": true})
		}
		e.printf("query result written to %s (%d bytes)\n", budget.file, len(raw))
		return nil
	}
	if !budget.full && int64(len(raw)) > budget.maxBytes {
		return usagef("query result is %d bytes, over --max-bytes %d; use --full or --file", len(raw), budget.maxBytes)
	}
	return e.writeRawJSON(raw)
}

const (
	exitOK    = 0
	exitError = 1
	exitUsage = 2
	// exitBadNews is the third outcome: the command RAN, and the answer is
	// bad — a metric drifted past its baseline, a health concern is red. It
	// is one code rather than one per command because a script's question
	// is the same either way: tell "the harness refused" (1) and "you typed
	// it wrong" (2) apart from "the numbers are worse".
	exitBadNews = 3
)

// env is one invocation: where output goes and what the global flags
// resolved to. Every command takes it rather than reading process state,
// so the whole router is testable without a filesystem or a backend.
type env struct {
	stdout io.Writer
	stderr io.Writer

	// instance selects which harness to talk to: an instance id or a
	// data root. Empty means "resolve it" (see instance.go).
	instance string
	// registryDir overrides where discovery rows are read and written.
	// Tests set it; a human never needs to.
	registryDir string
	// governorDir overrides where memory reservations are read and
	// written. Tests set it; a human never needs to.
	governorDir string
	// format is "text" (default) or "json".
	format string
	// pageID selects one registered frontend when an instance has multiple
	// pages. Empty is safe only when the backend has exactly one page.
	pageID string
	// writeErr is the first failed write through the print helpers. Run
	// reports it when the command otherwise succeeded, so a closed pipe
	// or a full disk is never a silent exit 0.
	writeErr error
}

func (e *env) jsonOutput() bool { return e.format == "json" }

// bindGlobals declares the global flags on a subcommand's flag set,
// defaulting to whatever the root parse already resolved. That is what
// makes both `ao-harness -o json info` and `ao-harness info -o json`
// work — an agent will type either.
func (e *env) bindGlobals(flags *flag.FlagSet) {
	flags.StringVar(&e.instance, "instance", e.instance, "instance id, unique idPrefix, or data root to act on")
	flags.StringVar(&e.registryDir, "registry-dir", e.registryDir, "override the harness instance registry directory")
	flags.StringVar(&e.format, "o", e.format, "output format: text or json")
	flags.StringVar(&e.pageID, "page-id", e.pageID, "exact frontend page identity for ui/perf/bench commands")
}

// bindJSONFlag keeps the long spelling available on commands that stream or
// otherwise commonly run alone. It is an alias for -o json, not a second
// output format, and inherits a global -o json default.
func (e *env) bindJSONFlag(flags *flag.FlagSet) *bool {
	return flags.Bool("json", e.jsonOutput(), "emit JSON (NDJSON for streaming commands)")
}

// usageErr marks a wrong-arguments failure, which exits 2 and prints
// usage. Everything else is an operational failure and exits 1: a script
// can tell "I typed it wrong" from "the harness said no".
type usageErr struct{ err error }

func (u usageErr) Error() string { return u.err.Error() }
func (u usageErr) Unwrap() error { return u.err }

func usagef(format string, args ...any) error {
	return usageErr{fmt.Errorf(format, args...)}
}

// exitCodeError carries a specific exit code for a command that has more
// than two outcomes. `bench --baseline` and `health` both do: the command
// SUCCEEDED and the answer is bad news, which a script must be able to
// tell from "the harness refused" (1) and "you typed it wrong" (2).
type exitCodeError struct {
	code int
	err  error
}

func (e exitCodeError) Error() string { return e.err.Error() }
func (e exitCodeError) Unwrap() error { return e.err }

// parsePermuted parses flags that may appear before, between, or after
// positional arguments, and returns the positionals. `--` ends flag
// parsing, which is how `send` passes a message that starts with a dash.
func parsePermuted(flags *flag.FlagSet, args []string) ([]string, error) {
	var trailing []string
	for i, arg := range args {
		if arg == "--" {
			trailing = append(trailing, args[i+1:]...)
			args = args[:i]
			break
		}
	}
	positionals := make([]string, 0, len(args))
	for {
		if err := flags.Parse(args); err != nil {
			return nil, err
		}
		rest := flags.Args()
		if len(rest) == 0 {
			return append(positionals, trailing...), nil
		}
		positionals = append(positionals, rest[0])
		args = rest[1:]
	}
}

// newFlagSet builds a subcommand flag set with the globals bound and
// flag-package output suppressed: this CLI prints its own usage.
func (e *env) newFlagSet(name string) *flag.FlagSet {
	flags := flag.NewFlagSet("ao-harness "+name, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	e.bindGlobals(flags)
	return flags
}

// parse is newFlagSet's companion: parse permuted, translating the flag
// package's own complaints into usage errors and answering -h with the
// subcommand's own flag list. Asking for help is not a failure, so it
// exits 0 (errHelp), which matters because an agent that greps a
// command's flags should not have to ignore an exit code to do it.
func (e *env) parse(flags *flag.FlagSet, args []string) ([]string, error) {
	rest, err := parsePermuted(flags, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			e.printf("usage: %s\n\nflags:\n%s", flags.Name(), flagDefaults(flags))
			return nil, errHelp
		}
		// A rejected flag is answered with THIS command's flag list. The
		// generic "run `ao-harness help`" sends a caller to the command
		// table, which is never where the answer is: they already picked
		// the command and got one flag wrong.
		return nil, usagef("%v\n\nflags for %s:\n%s", err, flags.Name(), flagDefaults(flags))
	}
	return rest, nil
}

// flagDefaults renders a flag set's own usage into a string, so it can
// travel inside an error rather than being printed out of band.
func flagDefaults(flags *flag.FlagSet) string {
	var buf bytes.Buffer
	flags.SetOutput(&buf)
	flags.PrintDefaults()
	flags.SetOutput(io.Discard)
	return buf.String()
}

// errHelp is -h: printed already, nothing failed.
var errHelp = errors.New("help requested")

// groupHelp answers `<group> -h` / `--help` for a command family. Every
// family routes on args[0], so without this a caller asking `events -h`
// what its subcommands are gets `unknown events subcommand "-h"` — the
// question answered as a mistake.
func groupHelp(e *env, group string, args []string, fallback ...string) (bool, error) {
	if len(args) == 0 {
		return false, nil
	}
	switch args[0] {
	case "-h", "--help", "-help", "help":
		subcommands := fallback
		if descriptor, ok := commandByName(group); ok && len(descriptor.children) > 0 {
			subcommands = commandNames(descriptor.children)
		}
		e.printf("usage: ao-harness %s <%s> [flags]\n\n", group, strings.Join(subcommands, "|"))
		e.printf("Run `ao-harness %s <subcommand> -h` for one subcommand's flags.\n", group)
		return true, nil
	}
	return false, nil
}

// writeJSON prints a value as indented JSON — the -o json shape.
func (e *env) writeJSON(value any) error {
	encoder := json.NewEncoder(e.stdout)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(value); err != nil {
		return fmt.Errorf("write JSON output: %w", err)
	}
	return nil
}

// writeJSONLine is the streaming counterpart to writeJSON. It deliberately
// keeps the encoder compact so each value is one complete NDJSON record.
func (e *env) writeJSONLine(value any) error {
	if err := json.NewEncoder(e.stdout).Encode(value); err != nil {
		return fmt.Errorf("write JSON line: %w", err)
	}
	return nil
}

// writeRawJSON prints a server result verbatim, re-indented. A CLI that
// re-marshalled through map[string]any would reorder every object and
// turn integers into floats; the bytes the backend sent are the answer.
func (e *env) writeRawJSON(raw json.RawMessage) error {
	if len(raw) == 0 {
		_, err := fmt.Fprintln(e.stdout, "null")
		return err
	}
	var buf bytes.Buffer
	if err := json.Indent(&buf, raw, "", "  "); err != nil {
		// Not valid JSON is a contract break, but printing what arrived
		// beats hiding it behind an encoder error.
		_, printErr := fmt.Fprintln(e.stdout, string(raw))
		return printErr
	}
	_, err := fmt.Fprintln(e.stdout, buf.String())
	return err
}

// recordWrite keeps the first output failure for Run to report.
func (e *env) recordWrite(err error) {
	if err != nil && e.writeErr == nil {
		e.writeErr = err
	}
}

func (e *env) printf(format string, args ...any) {
	_, err := fmt.Fprintf(e.stdout, format, args...)
	e.recordWrite(err)
}

// eprintf is printf for stderr.
func (e *env) eprintf(format string, args ...any) {
	_, err := fmt.Fprintf(e.stderr, format, args...)
	e.recordWrite(err)
}

// progressf keeps stdout a single JSON document when a command is run with
// -o json. Human-readable progress belongs on stdout in text mode, but it
// must never corrupt a pipeline consuming the JSON result.
func (e *env) progressf(format string, args ...any) {
	if e.jsonOutput() {
		e.eprintf(format, args...)
		return
	}
	e.printf(format, args...)
}

// warnf reports something that went wrong but did not fail the command.
// Always stderr, in both formats: a warning must not corrupt a JSON
// pipeline, and it must not be silently dropped either.
func (e *env) warnf(format string, args ...any) {
	e.eprintf("ao-harness: WARNING: "+format+"\n", args...)
}

// closeWarn closes a connection whose command result already stands and
// reports a failed close as a warning rather than dropping it.
func (e *env) closeWarn(what string, c io.Closer) {
	if err := c.Close(); err != nil {
		e.warnf("close %s: %v", what, err)
	}
}

// table writes aligned rows. Terse by design: a terminal reader wants
// the columns that identify a row, and -o json carries everything else.
func (e *env) table(header []string, rows [][]string) error {
	return writeTable(e.stdout, header, rows)
}

// tableString renders a table for the bench and health rollups, which
// compose it INTO a larger block of prose rather than writing it straight
// to the terminal.
func tableString(header []string, rows [][]string) string {
	var b strings.Builder
	if err := writeTable(&b, header, rows); err != nil {
		// Only the destination can fail a tabwriter, and a strings.Builder
		// never does.
		panic(fmt.Sprintf("render table: %v", err))
	}
	return b.String()
}

// writeTable is table's renderer.
func writeTable(out io.Writer, header []string, rows [][]string) error {
	var input bytes.Buffer
	if len(header) > 0 {
		input.WriteString(strings.Join(header, "\t") + "\n")
	}
	for _, row := range rows {
		input.WriteString(strings.Join(row, "\t") + "\n")
	}
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	if _, err := w.Write(input.Bytes()); err != nil {
		return err
	}
	return w.Flush()
}

// truncate keeps a table cell readable. Runes, not bytes: a title is
// user text and cutting a multi-byte rune in half would print a replacement
// character in the middle of a column.
func truncate(s string, max int) string {
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\n", " "), "\t", " ")
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	if max <= 1 {
		return string(runes[:max])
	}
	return string(runes[:max-1]) + "…"
}
