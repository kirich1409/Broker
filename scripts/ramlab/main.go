// Command ramlab performs a bounded experiment on a private macOS coordinator.
// It never connects to an installed service or modifies another profile.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"resourcebroker/internal/coordinator"
	"resourcebroker/internal/executor"
)

func check(ok bool, why string) {
	if !ok {
		panic(why)
	}
}

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "_exec":
			exe, err := os.Executable()
			if err != nil || len(os.Args) != 4 || os.Args[2] != exe || os.Args[3] != "worker" || !privateWorkerDir() {
				os.Exit(1)
			}
			os.Exit(executor.Gate(os.Args[2:]))
		case "worker":
			if len(os.Args) == 2 && privateWorkerDir() && worker() {
				return
			}
			os.Exit(1)
		}
	}
	path := flag.String("report", "", "new anonymous JSONL report")
	pilot := flag.Bool("pilot", false, "one rotation and short calibration for smoke testing only")
	acceptance := flag.Bool("acceptance", false, "exercise coordinator RAM admission in isolated profiles")
	series := flag.Int("series", 0, "acceptance series number (1..4)")
	flag.Parse()
	if *path == "" || flag.NArg() != 0 || (*acceptance && (*series < 1 || *series > 4)) || (!*acceptance && *series != 0) {
		flag.Usage()
		os.Exit(2)
	}
	defer func() {
		if v := recover(); v != nil {
			fmt.Fprintln(os.Stderr, "invalid experiment:", v)
			os.Exit(1)
		}
	}()
	report, err := os.OpenFile(*path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	check(err == nil, "new report required")
	defer report.Close()
	emit := func(row any) { check(json.NewEncoder(report).Encode(row) == nil, "write report") }
	dir, err := os.MkdirTemp("/private/tmp", "rb-ram-")
	check(err == nil, "temporary directory")
	defer os.RemoveAll(dir)
	cfg := "[pools.test]\ncapacity=2\n[workloads.build]\npool='test'\n"
	check(os.WriteFile(filepath.Join(dir, "broker.toml"), []byte(cfg), 0600) == nil, "profile")
	l := lab{}
	l.worker, err = os.Executable()
	check(err == nil, "executable")
	for i := range l.roots {
		l.roots[i], err = os.MkdirTemp(dir, "root")
		check(err == nil && exclusive(filepath.Join(l.roots[i], marker), []byte(fmt.Sprint(os.Getpid()))), "workspace")
	}
	if *acceptance {
		ok := l.acceptance(dir, cfg, *series, *pilot, emit)
		check(report.Sync() == nil, "sync report")
		check(ok, "incomplete acceptance series, inspect aggregate report")
		return
	}
	l.c, err = coordinator.Open(dir)
	check(err == nil, "open coordinator")
	defer l.c.Close()
	seconds, trials := 30, 5
	if *pilot {
		seconds, trials = 3, 1
	}
	b := calibrate(seconds)
	emit(b)
	l.reserve = b.Reserve
	for i := range l.roots {
		var peaks []int64
		for trial := 1; trial <= 4; trial++ {
			p := l.run(mode{Name: fmt.Sprintf("train%d", i)}, trial, i)
			emit(p)
			a := p.Tasks[0]
			if a.Peak != nil && *a.Peak > 0 && a.Quality == "sampled" && a.Samples >= 2 {
				peaks = append(peaks, *a.Peak)
			}
		}
		l.median[i] = median(peaks)
		check(l.median[i] <= 128*mib, "workload out of range")
	}
	emit(map[string]any{"median": l.median, "trials": trials})
	for i := range trials {
		for j := range modes {
			p := l.run(modes[(i+j)%len(modes)], i+1, 0, 1)
			emit(p)
		}
	}
	check(report.Sync() == nil, "sync report")
}
