// Command trajectories checks a chat export's training data, and renders it for a model.
// docs/site/reference/training-export.md.
//
//	go run ./scripts/trajectories validate export.zip
//	go run ./scripts/trajectories render -split train -o train.jsonl export.zip    for Muse Glimmer 1.5
package main

import (
	"archive/zip"
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"regexp"
	"slices"

	"github.com/Sh1d0w/switchboard-core/internal/trajectory"
	"github.com/Sh1d0w/switchboard-core/internal/trajectory/glimmer"
)

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "trajectories:", err)
		os.Exit(1)
	}
}

const usage = "usage: trajectories validate export.zip | trajectories render [-split train] [-effort high] [-cutoff-date yyyy-mm-dd] [-o rows.jsonl] export.zip"

func run(args []string, stdout, stderr io.Writer) (err error) {
	if len(args) == 0 || args[0] != "validate" && args[0] != "render" {
		return errors.New(usage)
	}
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	var opts glimmer.Options
	var split, out string
	if args[0] == "render" {
		fs.StringVar(&split, "split", "", "only this split: train, validation or unassigned")
		fs.StringVar(&out, "o", "", "the file to write (default: standard output)")
		fs.StringVar(&opts.Effort, "effort", "", "for rows without an effort the model has: low, medium, high or xhigh (default: leave them out)")
		fs.StringVar(&opts.CutoffDate, "cutoff-date", "", "the knowledge cutoff the system message names (default: the template's)")
	}
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New(usage)
	}
	if split != "" && split != trajectory.Train && split != trajectory.Validation && split != trajectory.Unassigned {
		return fmt.Errorf("-split %s: train, validation or unassigned", split)
	}
	z, err := zip.OpenReader(fs.Arg(0))
	if err != nil {
		return err
	}
	defer z.Close()

	// (checked whole first: nothing is written from a bad export)
	m, err := trajectory.ReadExport(&z.Reader, nil)
	if err != nil {
		return err
	}
	if args[0] == "validate" {
		fmt.Fprintf(stdout, "valid: %d trajectories (%s version %d), train %d, validation %d, unassigned %d, fidelity %v\n",
			m.Trajectories.Rows, m.Schema, m.Version, m.Split.Train.Rows, m.Split.Validation.Rows, m.Split.Unassigned, m.Fidelity)
		if m.Split.Error != "" {
			fmt.Fprintln(stdout, "not split:", m.Split.Error)
		}
		return nil
	}

	w := bufio.NewWriter(stdout)
	if out != "" {
		f, cerr := os.Create(out)
		if cerr != nil {
			return cerr
		}
		defer func() { err = errors.Join(err, f.Close()) }()
		w = bufio.NewWriter(f)
	}
	rows, turns, ofTurns := 0, 0, 0
	refused := map[string]int{}
	_, err = trajectory.ReadExport(&z.Reader, func(t *trajectory.Trajectory) error {
		if split != "" && t.Split != split {
			return nil
		}
		ofTurns += len(t.Turns)
		r, err := glimmer.Render(t, opts)
		if err != nil {
			refused[callID.ReplaceAllString(err.Error(), "a call")]++
			return nil
		}
		line, err := r.Marshal()
		if err != nil {
			return err
		}
		rows++
		turns += r.Turns
		_, err = w.Write(line)
		return err
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(stderr, "rendered %d rows, %d of %d turns (%s)\n", rows, turns, ofTurns, glimmer.Format)
	for _, why := range slices.Sorted(maps.Keys(refused)) {
		fmt.Fprintf(stderr, "left out %d: %s\n", refused[why], why)
	}
	return w.Flush()
}

var callID = regexp.MustCompile(`\bcall call_\d+`)
