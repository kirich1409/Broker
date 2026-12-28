package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCalibration(t *testing.T) {
	series := make([]int64, 121)
	p95, peak, reserve := allowance(series)
	if p95 != 0 || peak != 0 || reserve != 16*mib {
		t.Fatal(p95, peak, reserve)
	}
	for i := range 6 {
		series[i] = 32 * mib
	}
	series[0]++
	p95, peak, reserve = allowance(series)
	if p95 != 32*mib || peak != 32*mib+1 || reserve != 48*mib {
		t.Fatal(p95, peak, reserve)
	}
	if median([]int64{8, 5, 4, 10}) != 6 || median([]int64{1, 8, 2}) != 2 {
		t.Fatal("median")
	}
}

func TestPressureCoverage(t *testing.T) {
	var p pair
	p.account(1, 10)
	p.account(2, 20)
	p.account(4, 30)
	p.account(0, 40)
	p.account(2, 251)
	if p.UnknownMS != 291 || p.PressureMS != 50 {
		t.Fatal(p)
	}
}

func TestPrivateWorker(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if marked(dir, 10) || !exclusive(filepath.Join(dir, marker), []byte("10")) || !marked(dir, 10) || marked(dir, 11) {
		t.Fatal("wrong workspace")
	}
	target := filepath.Join(dir, "proof")
	if !exclusive(target, []byte("guard")) || exclusive(target, []byte("bad")) || marked(dir, 10) {
		t.Fatal("replaced existing file")
	}
	link := filepath.Join(dir, "stamp")
	if err := os.Symlink(target, link); err != nil || exclusive(link, []byte("bad")) {
		t.Fatal("followed symlink", err)
	}
	data, err := os.ReadFile(target)
	if err != nil || string(data) != "guard" {
		t.Fatal("proof changed")
	}
}
