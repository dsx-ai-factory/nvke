// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Command wait-for-clock holds the start of a node until the clock of its
// machine has a right value. The entry point of the node image for pod
// machines runs it as its last step before systemd.
//
// Nothing waits on a machine whose kernel has a start value for its clock. On
// amd64 the kernel always has one: it reads the clock of the platform at its
// boot, with or without an RTC device. A Kata guest on amd64 has no RTC device
// and a right clock, and no time service ever marks that clock as
// synchronized. On arm64 the start value comes from an RTC device. A Kata
// guest on Cloud Hypervisor that boots with ACPI on arm64 has none. Its clock
// starts months in the past, and the time service of the guest sets it some
// seconds after the boot. The container of a node starts before that. A node
// with a clock in the past refuses each certificate that is not valid yet for
// it, and it gives its own certificates a wrong date.
//
// With no start value the program waits until the kernel says that the clock
// is synchronized: the STA_UNSYNC bit of adjtimex is clear. The kernel sets
// that bit at boot and again at each step of the clock, and only a time
// service clears it. After the limit the program ends with an error and the
// node does not start. The files of a node that started with a wrong clock
// stay on its volumes, and the join token of its SPIRE agent works one time. A
// container that ends is started again in the same machine, where the time
// service has had more time.
package main

import (
	"flag"
	"fmt"
	"log/slog"
	"os"
	"runtime"
	"time"
)

// guard takes the machine through function values, so a test needs no real
// clock.
type guard struct {
	hasStartClock func() bool          // the kernel has a start value for its clock
	unsynced      func() (bool, error) // the kernel says that the clock is not synchronized
	now           func() time.Time
	sleep         func(time.Duration)
	limit         time.Duration // the longest wait
	interval      time.Duration // the time between two reads of the clock status
}

// wait returns how long it waited for a synchronized clock. A machine whose
// kernel has a start value for its clock does not wait, and waited is false for
// it.
func (g guard) wait() (elapsed time.Duration, waited bool, err error) {
	if g.hasStartClock() {
		return 0, false, nil
	}
	start := g.now()
	for {
		unsynced, err := g.unsynced()
		if err != nil {
			return 0, true, fmt.Errorf("reading the clock status: %w", err)
		}
		elapsed = g.now().Sub(start)
		if !unsynced {
			return elapsed, true, nil
		}
		if elapsed >= g.limit {
			return elapsed, true, fmt.Errorf("the clock is not synchronized after %s", elapsed.Round(time.Millisecond))
		}
		g.sleep(g.interval)
	}
}

// startClock says if the kernel of a machine has a start value for its clock.
// On amd64 the kernel reads the clock of the platform at its boot, the CMOS
// clock or the clock of the hypervisor, so it has one with or without an RTC
// device. On each other architecture it has one only from an RTC device.
func startClock(arch string, rtcDevice func() bool) bool {
	return arch == "amd64" || rtcDevice()
}

// rtcDevice says if the machine has an RTC device.
func rtcDevice() bool {
	_, err := os.Stat("/sys/class/rtc/rtc0")
	return err == nil
}

func main() {
	g := guard{
		hasStartClock: func() bool { return startClock(runtime.GOARCH, rtcDevice) },
		unsynced:      clockUnsynced,
		now:           time.Now,
		sleep:         time.Sleep,
		interval:      250 * time.Millisecond,
	}
	flag.DurationVar(&g.limit, "limit", 60*time.Second, "the longest wait for a synchronized clock")
	flag.Parse()

	before := time.Now().UTC().Format(time.RFC3339)
	elapsed, waited, err := g.wait()
	if err != nil {
		slog.Error("wait-for-clock: the kernel has no start value for its clock and the clock is not synchronized, the node does not start",
			"clock", time.Now().UTC().Format(time.RFC3339), "err", err)
		os.Exit(1)
	}
	if !waited {
		slog.Info("wait-for-clock: the kernel has a start value for its clock, no wait")
		return
	}
	slog.Info("wait-for-clock: the kernel has no start value for its clock, waited for a synchronized clock",
		"waited", elapsed.Round(time.Millisecond).String(), "clockBefore", before, "clock", time.Now().UTC().Format(time.RFC3339))
}
