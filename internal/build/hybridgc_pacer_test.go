/*
 * Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package build

import (
	"bufio"
	"fmt"
	"math"
	"math/rand"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// goRefPacer mirrors Go 1.27's runtime/mgcpacer.go pure decision state machine
// so HybridGC's C11 pacer can be verified differentially against Go's formulas
// across Go's own mgcpacer_test.go scenarios.
type goRefPacer struct {
	gcPercent            int32
	memoryLimit          int64
	defaultHeapMinimum   uint64
	heapMinimum          uint64
	heapMarked           uint64
	heapLive             uint64
	heapScan             uint64
	lastHeapScan         uint64
	lastStackScan        uint64
	maxStackScan         uint64
	globalsScan          uint64
	heapScanWork         int64
	stackScanWork        int64
	globalsScanWork      int64
	mappedReady          uint64
	heapFree             uint64
	heapAlloc            uint64
	triggered            uint64
	markStartTime        int64
	assistTime           int64
	idleMarkTime         int64
	gcPercentHeapGoal    uint64
	sweepDistMinTrigger  uint64
	runway               uint64
	lastHeapGoal         uint64
	consMark             float64
	lastConsMark         [4]float64
	assistWorkPerByte    float64
	assistBytesPerWork   float64
	dedicatedMarkWorkers int64
	fractionalUtilGoal   float64
}

const (
	goRefBGUtil              = 0.25
	goRefGoalUtil            = 0.25
	goRefDefaultHeapMin      = 4 << 20
	goRefSweepMinHeapDist    = 1 << 20
	goRefMinRunway           = 64 << 10
	goRefMemLimitMinHeadroom = 1 << 20
	goRefMemLimitHeadroomPct = 3
	goRefTriggerRatioDen     = 64
	goRefMinTriggerRatioNum  = 45
	goRefMaxTriggerRatioNum  = 61
)

func newGoRefPacer(gcPercent int32, memoryLimit int64, defaultHeapMin uint64) *goRefPacer {
	if defaultHeapMin == 0 {
		defaultHeapMin = goRefDefaultHeapMin
	}
	c := &goRefPacer{
		defaultHeapMinimum: defaultHeapMin,
		heapMinimum:        defaultHeapMin,
		triggered:          ^uint64(0),
		memoryLimit:        math.MaxInt64,
	}
	c.setGCPercent(gcPercent)
	c.setMemoryLimit(memoryLimit)
	c.commit(true)
	return c
}

func (c *goRefPacer) setGCPercent(in int32) int32 {
	out := c.gcPercent
	if in < 0 {
		in = -1
	}
	if in >= 0 {
		c.heapMinimum = c.defaultHeapMinimum * uint64(in) / 100
	} else {
		c.heapMinimum = 0
	}
	c.gcPercent = in
	return out
}

func (c *goRefPacer) setMemoryLimit(in int64) int64 {
	out := c.memoryLimit
	if in >= 0 {
		c.memoryLimit = in
	}
	return out
}

func (c *goRefPacer) memoryLimitHeapGoal() uint64 {
	memoryLimit := uint64(c.memoryLimit)
	var nonHeapMemory uint64
	if c.heapFree+c.heapAlloc <= c.mappedReady {
		nonHeapMemory = c.mappedReady - c.heapFree - c.heapAlloc
	}
	var overage uint64
	if c.mappedReady > memoryLimit {
		overage = c.mappedReady - memoryLimit
	}
	if nonHeapMemory+overage >= memoryLimit {
		return c.heapMarked
	}
	goal := memoryLimit - (nonHeapMemory + overage)
	headroom := goal / 100 * goRefMemLimitHeadroomPct
	if headroom < goRefMemLimitMinHeadroom {
		headroom = goRefMemLimitMinHeadroom
	}
	if goal < headroom || goal-headroom < headroom {
		goal = headroom
	} else {
		goal = goal - headroom
	}
	if goal < c.heapMarked {
		goal = c.heapMarked
	}
	return goal
}

func (c *goRefPacer) heapGoalInternal() (goal, minTrigger uint64) {
	goal = c.gcPercentHeapGoal
	if newGoal := c.memoryLimitHeapGoal(); newGoal < goal {
		goal = newGoal
	} else {
		sweepDistTrigger := c.sweepDistMinTrigger
		if sweepDistTrigger > goal {
			goal = sweepDistTrigger
		}
		minTrigger = sweepDistTrigger
		if c.triggered != ^uint64(0) && goal < c.triggered+goRefMinRunway {
			goal = c.triggered + goRefMinRunway
		}
	}
	return
}

func (c *goRefPacer) heapGoal() uint64 {
	goal, _ := c.heapGoalInternal()
	return goal
}

func (c *goRefPacer) trigger() (uint64, uint64) {
	goal, minTrigger := c.heapGoalInternal()
	if c.heapMarked >= goal {
		return goal, goal
	}
	if minTrigger < c.heapMarked {
		minTrigger = c.heapMarked
	}
	triggerLowerBound := ((goal-c.heapMarked)/goRefTriggerRatioDen)*goRefMinTriggerRatioNum + c.heapMarked
	if minTrigger < triggerLowerBound {
		minTrigger = triggerLowerBound
	}
	maxTrigger := ((goal-c.heapMarked)/goRefTriggerRatioDen)*goRefMaxTriggerRatioNum + c.heapMarked
	if goal > c.defaultHeapMinimum && goal-c.defaultHeapMinimum > maxTrigger {
		maxTrigger = goal - c.defaultHeapMinimum
	}
	if maxTrigger < minTrigger {
		maxTrigger = minTrigger
	}
	var trigger uint64
	if c.runway > goal {
		trigger = minTrigger
	} else {
		trigger = goal - c.runway
	}
	if trigger < minTrigger {
		trigger = minTrigger
	}
	if trigger > maxTrigger {
		trigger = maxTrigger
	}
	return trigger, goal
}

func (c *goRefPacer) commit(isSweepDone bool) {
	if isSweepDone {
		c.sweepDistMinTrigger = 0
	} else {
		c.sweepDistMinTrigger = c.heapLive + goRefSweepMinHeapDist
	}
	gcPercentHeapGoal := ^uint64(0)
	if c.gcPercent >= 0 {
		gcPercentHeapGoal = c.heapMarked + (c.heapMarked+c.lastStackScan+c.globalsScan)*uint64(c.gcPercent)/100
	}
	if gcPercentHeapGoal < c.heapMinimum {
		gcPercentHeapGoal = c.heapMinimum
	}
	c.gcPercentHeapGoal = gcPercentHeapGoal
	c.runway = uint64((c.consMark * (1 - goRefGoalUtil) / goRefGoalUtil) * float64(c.lastHeapScan+c.lastStackScan+c.globalsScan))
}

func (c *goRefPacer) startCycle(markStartTime int64, procs int) {
	c.heapScanWork = 0
	c.stackScanWork = 0
	c.globalsScanWork = 0
	c.assistTime = 0
	c.idleMarkTime = 0
	c.markStartTime = markStartTime
	c.triggered = c.heapLive

	totalUtilizationGoal := float64(procs) * goRefBGUtil
	dedicated := int64(totalUtilizationGoal + 0.5)
	utilError := float64(dedicated)/totalUtilizationGoal - 1
	const maxUtilError = 0.3
	if utilError < -maxUtilError || utilError > maxUtilError {
		if float64(dedicated) > totalUtilizationGoal {
			dedicated--
		}
		c.fractionalUtilGoal = (totalUtilizationGoal - float64(dedicated)) / float64(procs)
	} else {
		c.fractionalUtilGoal = 0
	}
	c.dedicatedMarkWorkers = dedicated
	c.revise()
}

func (c *goRefPacer) revise() {
	gcPercent := c.gcPercent
	if gcPercent < 0 {
		gcPercent = 100000
	}
	live := c.heapLive
	scan := c.heapScan
	work := c.heapScanWork + c.stackScanWork + c.globalsScanWork
	heapGoal := int64(c.heapGoal())
	scanWorkExpected := int64(c.lastHeapScan + c.lastStackScan + c.globalsScan)
	maxScanWork := int64(scan + c.maxStackScan + c.globalsScan)
	if work > scanWorkExpected {
		hardGoal := int64((1.0 + float64(gcPercent)/100.0) * float64(heapGoal))
		var extHeapGoal int64
		if scanWorkExpected > 0 {
			extHeapGoal = int64(float64(heapGoal-int64(c.triggered))/float64(scanWorkExpected)*float64(maxScanWork)) + int64(c.triggered)
		} else if heapGoal > int64(c.triggered) {
			extHeapGoal = hardGoal
		} else {
			extHeapGoal = heapGoal
		}
		scanWorkExpected = maxScanWork
		if extHeapGoal > hardGoal {
			extHeapGoal = hardGoal
		}
		heapGoal = extHeapGoal
	}
	if int64(live) > heapGoal {
		heapGoal = int64(float64(heapGoal) * 1.1)
		scanWorkExpected = maxScanWork
	}
	scanWorkRemaining := scanWorkExpected - work
	if scanWorkRemaining < 1000 {
		scanWorkRemaining = 1000
	}
	heapRemaining := heapGoal - int64(live)
	if heapRemaining <= 0 {
		heapRemaining = 1
	}
	c.assistWorkPerByte = float64(scanWorkRemaining) / float64(heapRemaining)
	c.assistBytesPerWork = float64(heapRemaining) / float64(scanWorkRemaining)
}

func (c *goRefPacer) endCycle(now int64, procs int) {
	c.lastHeapGoal = c.heapGoal()
	assistDuration := now - c.markStartTime
	utilization := goRefBGUtil
	if assistDuration > 0 && procs > 0 {
		utilization += float64(c.assistTime) / float64(assistDuration*int64(procs))
	}
	if c.heapLive <= c.triggered {
		return
	}
	idleUtilization := 0.0
	if assistDuration > 0 && procs > 0 {
		idleUtilization = float64(c.idleMarkTime) / float64(assistDuration*int64(procs))
	}
	scanWork := c.heapScanWork + c.stackScanWork + c.globalsScanWork
	if scanWork <= 0 {
		return
	}
	if utilization >= 0.999 {
		utilization = 0.999
	}
	currentConsMark := (float64(c.heapLive-c.triggered) * (utilization + idleUtilization)) /
		(float64(scanWork) * (1 - utilization))
	c.consMark = currentConsMark
	for i := range c.lastConsMark {
		if c.lastConsMark[i] > c.consMark {
			c.consMark = c.lastConsMark[i]
		}
	}
	copy(c.lastConsMark[:], c.lastConsMark[1:])
	c.lastConsMark[len(c.lastConsMark)-1] = currentConsMark
}

func (c *goRefPacer) resetLive(bytesMarked uint64) {
	c.heapMarked = bytesMarked
	c.heapLive = bytesMarked
	c.heapScan = uint64(c.heapScanWork)
	c.lastHeapScan = uint64(c.heapScanWork)
	c.lastStackScan = uint64(c.stackScanWork)
	c.triggered = ^uint64(0)
}

type cPacerState struct {
	trigger           uint64
	goal              uint64
	assistWorkPerByte float64
	consMark          float64
	runway            uint64
	heapLive          uint64
	heapMarked        uint64
	triggered         uint64
	dedicatedWorkers  int64
	fractionalUtil    float64
}

type cPacerClient struct {
	cmd    *exec.Cmd
	stdin  *bufio.Writer
	stdout *bufio.Scanner
}

func startCPacerDriver(t *testing.T, binary string) *cPacerClient {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), binary)
	inPipe, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("StdinPipe: %v", err)
	}
	outPipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start pacer driver: %v", err)
	}
	cl := &cPacerClient{
		cmd:    cmd,
		stdin:  bufio.NewWriter(inPipe),
		stdout: bufio.NewScanner(outPipe),
	}
	t.Cleanup(func() {
		_, _ = fmt.Fprintln(cl.stdin, "QUIT")
		_ = cl.stdin.Flush()
		_ = inPipe.Close()
		_ = cmd.Wait()
	})
	return cl
}

func (cl *cPacerClient) send(t *testing.T, format string, args ...any) cPacerState {
	t.Helper()
	if _, err := fmt.Fprintf(cl.stdin, format+"\n", args...); err != nil {
		t.Fatalf("write driver cmd: %v", err)
	}
	if err := cl.stdin.Flush(); err != nil {
		t.Fatalf("flush driver cmd: %v", err)
	}
	for cl.stdout.Scan() {
		line := cl.stdout.Text()
		if !strings.HasPrefix(line, "STATE ") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 11 {
			t.Fatalf("unexpected STATE line: %q", line)
		}
		parseU64 := func(s string) uint64 {
			v, err := strconv.ParseUint(s, 10, 64)
			if err != nil {
				t.Fatalf("parse uint64 %q: %v", s, err)
			}
			return v
		}
		parseI64 := func(s string) int64 {
			v, err := strconv.ParseInt(s, 10, 64)
			if err != nil {
				t.Fatalf("parse int64 %q: %v", s, err)
			}
			return v
		}
		parseF64 := func(s string) float64 {
			v, err := strconv.ParseFloat(s, 64)
			if err != nil {
				t.Fatalf("parse float64 %q: %v", s, err)
			}
			return v
		}
		return cPacerState{
			trigger:           parseU64(fields[1]),
			goal:              parseU64(fields[2]),
			assistWorkPerByte: parseF64(fields[3]),
			consMark:          parseF64(fields[4]),
			runway:            parseU64(fields[5]),
			heapLive:          parseU64(fields[6]),
			heapMarked:        parseU64(fields[7]),
			triggered:         parseU64(fields[8]),
			dedicatedWorkers:  parseI64(fields[9]),
			fractionalUtil:    parseF64(fields[10]),
		}
	}
	t.Fatalf("pacer driver EOF (err=%v)", cl.stdout.Err())
	return cPacerState{}
}

func assertPacerParity(t *testing.T, label string, g *goRefPacer, c cPacerState) {
	t.Helper()
	gTrig, gGoal := g.trigger()
	if gTrig != c.trigger {
		t.Fatalf("%s: trigger mismatch: Go=%d C=%d", label, gTrig, c.trigger)
	}
	if gGoal != c.goal {
		t.Fatalf("%s: goal mismatch: Go=%d C=%d", label, gGoal, c.goal)
	}
	if g.runway != c.runway {
		t.Fatalf("%s: runway mismatch: Go=%d C=%d", label, g.runway, c.runway)
	}
	if g.heapLive != c.heapLive {
		t.Fatalf("%s: heapLive mismatch: Go=%d C=%d", label, g.heapLive, c.heapLive)
	}
	if g.heapMarked != c.heapMarked {
		t.Fatalf("%s: heapMarked mismatch: Go=%d C=%d", label, g.heapMarked, c.heapMarked)
	}
	if g.triggered != c.triggered {
		t.Fatalf("%s: triggered mismatch: Go=%d C=%d", label, g.triggered, c.triggered)
	}
	if g.dedicatedMarkWorkers != c.dedicatedWorkers {
		t.Fatalf("%s: dedicatedWorkers mismatch: Go=%d C=%d", label, g.dedicatedMarkWorkers, c.dedicatedWorkers)
	}
	checkFloat := func(name string, gv, cv float64) {
		if math.IsNaN(cv) || math.IsInf(cv, 0) {
			t.Fatalf("%s: C %s is non-finite: %v (Go=%v)", label, name, cv, gv)
		}
		diff := math.Abs(gv - cv)
		scale := math.Max(1.0, math.Abs(gv))
		if diff > 1e-12*scale {
			t.Fatalf("%s: %s mismatch: Go=%.17g C=%.17g (diff=%g)", label, name, gv, cv, diff)
		}
	}
	checkFloat("assistWorkPerByte", g.assistWorkPerByte, c.assistWorkPerByte)
	checkFloat("consMark", g.consMark, c.consMark)
	checkFloat("fractionalUtilGoal", g.fractionalUtilGoal, c.fractionalUtil)
}

type pacerStream func() float64

func pacerConst(c float64) pacerStream { return func() float64 { return c } }
func pacerUnit(c float64) pacerStream {
	first := true
	return func() float64 {
		if first {
			first = false
			return c
		}
		return 0
	}
}
func pacerRamp(c float64, steps int) pacerStream {
	i := 0
	return func() float64 {
		if i >= steps {
			return c
		}
		v := c * float64(i) / float64(steps)
		i++
		return v
	}
}
func pacerOscillate(amp float64, phase, period int) pacerStream {
	i := phase
	return func() float64 {
		v := amp * math.Sin(2*math.Pi*float64(i)/float64(period))
		i++
		return v
	}
}
func pacerRandom(amp float64, seed int64) pacerStream {
	r := rand.New(rand.NewSource(seed))
	return func() float64 { return ((r.Float64() - 0.5) * 2) * amp }
}
func (s pacerStream) delay(cycles int) pacerStream {
	i := 0
	return func() float64 {
		if i < cycles {
			i++
			return 0
		}
		return s()
	}
}
func (s pacerStream) offset(delta float64) pacerStream {
	return func() float64 { return s() + delta }
}
func (s pacerStream) sum(others ...pacerStream) pacerStream {
	return func() float64 {
		total := s()
		for _, o := range others {
			total += o()
		}
		return total
	}
}
func (s pacerStream) clamp(lo, hi float64) pacerStream {
	return func() float64 {
		v := s()
		if v < lo {
			return lo
		}
		if v > hi {
			return hi
		}
		return v
	}
}
func (s pacerStream) minVal(lo float64) pacerStream {
	return func() float64 {
		if v := s(); v < lo {
			return lo
		} else {
			return v
		}
	}
}
func (s pacerStream) quantize(q float64) pacerStream {
	return func() float64 { return math.Round(s()/q) * q }
}

func buildCPacerDriver(t *testing.T) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "pacer-driver")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	args := []string{
		"-O2", "-std=c11",
		"-I../../runtime/internal/clite/hybridgc/_wrap",
		"testdata/hybridgc/pacer_driver.c",
		"-o", binary,
	}
	if runtime.GOOS != "windows" {
		args = append(args, "-lm")
	}
	if output, err := exec.CommandContext(t.Context(), "clang", args...).CombinedOutput(); err != nil {
		t.Fatalf("compile pacer driver: %v\n%s", err, output)
	}
	return binary
}

func TestHybridGCPacerParityWithGo(t *testing.T) {
	driverBin := buildCPacerDriver(t)

	type cycleResult struct {
		heapLive      uint64
		heapTrigger   uint64
		heapPeak      uint64
		heapGoal      uint64
		gcUtilization float64
	}
	type goldenPoint struct {
		cycle   int
		live    uint64
		trigger uint64
		peak    uint64
		goal    uint64
	}
	// Reference trajectories captured directly from upstream Go 1.27.3
	// (`go test -v runtime -run '^TestGcPacer/(Steady|MaintainMemoryLimitNoGCPercent)$'`).
	go127SteadyGolden := []goldenPoint{
		{1, 0, 3997696, 4026999, 4194304},
		{2, 291447, 4011349, 4063884, 4194304},
		{5, 1771807, 4034497, 4298201, 4194304},
		{6, 2950370, 5677996, 6093215, 5941700},
		{10, 13221879, 25315515, 26776027, 26484718},
		{13, 20886436, 39968950, 41813831, 41813832},
		{16, 20886438, 39968953, 41813835, 41813836},
	}
	go127MemLimitGolden := []goldenPoint{
		{1, 0, 516570481, 516599784, 520764785},
		{8, 54910575, 515920438, 524798437, 520764785},
		{12, 335544378, 491180683, 525694806, 520764785},
		{13, 391467783, 486250662, 520764784, 520764785},
		{16, 391467782, 486250662, 520764784, 520764785},
	}
	assertMatchesGolden := func(t *testing.T, c []cycleResult, golden []goldenPoint) {
		t.Helper()
		n := len(c)
		for _, g := range golden {
			if g.cycle != n {
				continue
			}
			got := c[n-1]
			if got.heapLive != g.live || got.heapTrigger != g.trigger || got.heapPeak != g.peak || got.heapGoal != g.goal {
				t.Errorf("cycle %d diverged from Go 1.27.3 golden trace: got %d->%d->%d (goal %d), want %d->%d->%d (goal %d)",
					n, got.heapLive, got.heapTrigger, got.heapPeak, got.heapGoal, g.live, g.trigger, g.peak, g.goal)
			}
		}
	}
	goalRatio := func(r cycleResult) float64 {
		return float64(r.heapPeak) / float64(r.heapGoal)
	}
	assertInRange := func(t *testing.T, name string, got, lo, hi float64) {
		t.Helper()
		if got < lo || got > hi {
			t.Errorf("%s=%g out of [%g, %g]", name, got, lo, hi)
		}
	}
	assertInEps := func(t *testing.T, name string, got, want, eps float64) {
		t.Helper()
		if math.Abs(got-want) > eps {
			t.Errorf("%s=%g want %g±%g", name, got, want, eps)
		}
	}

	type scenario struct {
		name          string
		gcPercent     int32
		memoryLimit   int64
		globalsBytes  uint64
		nCores        int
		allocRate     pacerStream
		scanRate      pacerStream
		growthRate    pacerStream
		scannableFrac pacerStream
		stackBytes    pacerStream
		length        int
		checker       func(t *testing.T, c []cycleResult)
	}

	applyMemLimitHeadroom := func(limit uint64) uint64 {
		h := limit / 100 * goRefMemLimitHeadroomPct
		if h < goRefMemLimitMinHeadroom {
			h = goRefMemLimitMinHeadroom
		}
		return limit - h
	}

	scenarios := []scenario{
		{
			name:          "Steady",
			gcPercent:     100,
			memoryLimit:   math.MaxInt64,
			globalsBytes:  32 << 10,
			nCores:        8,
			allocRate:     pacerConst(33.0),
			scanRate:      pacerConst(1024.0),
			growthRate:    pacerConst(2.0).sum(pacerRamp(-1.0, 12)),
			scannableFrac: pacerConst(1.0),
			stackBytes:    pacerConst(8192),
			length:        50,
			checker: func(t *testing.T, c []cycleResult) {
				assertMatchesGolden(t, c, go127SteadyGolden)
				if n := len(c); n >= 25 {
					assertInEps(t, "GC utilization", c[n-1].gcUtilization, goRefGoalUtil, 0.005)
					assertInEps(t, "GC utilization delta", c[n-1].gcUtilization, c[n-2].gcUtilization, 0.005)
					assertInRange(t, "goal ratio", goalRatio(c[n-1]), 0.95, 1.05)
				}
			},
		},
		{
			name:          "SteadyBigStacks",
			gcPercent:     100,
			memoryLimit:   math.MaxInt64,
			globalsBytes:  32 << 10,
			nCores:        8,
			allocRate:     pacerConst(132.0),
			scanRate:      pacerConst(1024.0),
			growthRate:    pacerConst(2.0).sum(pacerRamp(-1.0, 12)),
			scannableFrac: pacerConst(1.0),
			stackBytes:    pacerConst(2048).sum(pacerRamp(128<<20, 8)),
			length:        50,
			checker: func(t *testing.T, c []cycleResult) {
				if n := len(c); n >= 25 {
					assertInEps(t, "GC utilization", c[n-1].gcUtilization, goRefGoalUtil, 0.005)
					assertInRange(t, "goal ratio", goalRatio(c[n-1]), 0.95, 1.05)
				}
			},
		},
		{
			name:          "SteadyBigGlobals",
			gcPercent:     100,
			memoryLimit:   math.MaxInt64,
			globalsBytes:  128 << 20,
			nCores:        8,
			allocRate:     pacerConst(132.0),
			scanRate:      pacerConst(1024.0),
			growthRate:    pacerConst(2.0).sum(pacerRamp(-1.0, 12)),
			scannableFrac: pacerConst(1.0),
			stackBytes:    pacerConst(8192),
			length:        50,
			checker: func(t *testing.T, c []cycleResult) {
				if n := len(c); n >= 25 {
					assertInEps(t, "GC utilization", c[n-1].gcUtilization, goRefGoalUtil, 0.005)
					assertInRange(t, "goal ratio", goalRatio(c[n-1]), 0.95, 1.05)
				}
			},
		},
		{
			name:          "StepAlloc",
			gcPercent:     100,
			memoryLimit:   math.MaxInt64,
			globalsBytes:  32 << 10,
			nCores:        8,
			allocRate:     pacerConst(33.0).sum(pacerRamp(66.0, 1).delay(50)),
			scanRate:      pacerConst(1024.0),
			growthRate:    pacerConst(2.0).sum(pacerRamp(-1.0, 12)),
			scannableFrac: pacerConst(1.0),
			stackBytes:    pacerConst(8192),
			length:        100,
			checker: func(t *testing.T, c []cycleResult) {
				if n := len(c); (n >= 25 && n < 50) || n >= 75 {
					assertInEps(t, "GC utilization", c[n-1].gcUtilization, c[n-2].gcUtilization, 0.005)
					assertInRange(t, "goal ratio", goalRatio(c[n-1]), 0.95, 1.05)
				}
			},
		},
		{
			name:          "HeavyStepAlloc",
			gcPercent:     100,
			memoryLimit:   math.MaxInt64,
			globalsBytes:  32 << 10,
			nCores:        8,
			allocRate:     pacerConst(33.0).sum(pacerRamp(330.0, 1).delay(50)),
			scanRate:      pacerConst(1024.0),
			growthRate:    pacerConst(2.0).sum(pacerRamp(-1.0, 12)),
			scannableFrac: pacerConst(1.0),
			stackBytes:    pacerConst(8192),
			length:        100,
			checker: func(t *testing.T, c []cycleResult) {
				if n := len(c); (n >= 25 && n < 50) || n >= 75 {
					assertInEps(t, "GC utilization", c[n-1].gcUtilization, c[n-2].gcUtilization, 0.005)
					assertInRange(t, "goal ratio", goalRatio(c[n-1]), 0.95, 1.05)
				}
			},
		},
		{
			name:          "StepScannableFrac",
			gcPercent:     100,
			memoryLimit:   math.MaxInt64,
			globalsBytes:  32 << 10,
			nCores:        8,
			allocRate:     pacerConst(128.0),
			scanRate:      pacerConst(1024.0),
			growthRate:    pacerConst(2.0).sum(pacerRamp(-1.0, 12)),
			scannableFrac: pacerConst(0.2).sum(pacerUnit(0.5).delay(50)),
			stackBytes:    pacerConst(8192),
			length:        100,
			checker: func(t *testing.T, c []cycleResult) {
				if n := len(c); (n >= 25 && n < 50) || n >= 75 {
					assertInEps(t, "GC utilization", c[n-1].gcUtilization, c[n-2].gcUtilization, 0.005)
					assertInRange(t, "goal ratio", goalRatio(c[n-1]), 0.95, 1.05)
				}
			},
		},
		{
			name:          "HighGOGC",
			gcPercent:     1500,
			memoryLimit:   math.MaxInt64,
			globalsBytes:  32 << 10,
			nCores:        8,
			allocRate:     pacerRandom(7, 0x53).offset(165),
			scanRate:      pacerConst(1024.0),
			growthRate:    pacerConst(2.0).sum(pacerRamp(-1.0, 12), pacerRandom(0.01, 0x1), pacerUnit(14).delay(25)),
			scannableFrac: pacerConst(1.0),
			stackBytes:    pacerConst(8192),
			length:        50,
			checker: func(t *testing.T, c []cycleResult) {
				if n := len(c); n > 12 {
					if n == 26 {
						assertInRange(t, "goal ratio", goalRatio(c[n-1]), 0.90, 15.0)
					} else {
						assertInRange(t, "goal ratio", goalRatio(c[n-1]), 0.90, 1.05)
					}
					assertInEps(t, "GC utilization", c[n-1].gcUtilization, c[n-2].gcUtilization, 0.03)
				}
			},
		},
		{
			name:          "OscAlloc",
			gcPercent:     100,
			memoryLimit:   math.MaxInt64,
			globalsBytes:  32 << 10,
			nCores:        8,
			allocRate:     pacerOscillate(13, 0, 8).offset(67),
			scanRate:      pacerConst(1024.0),
			growthRate:    pacerConst(2.0).sum(pacerRamp(-1.0, 12)),
			scannableFrac: pacerConst(1.0),
			stackBytes:    pacerConst(8192),
			length:        50,
			checker: func(t *testing.T, c []cycleResult) {
				if n := len(c); n > 12 {
					assertInRange(t, "goal ratio", goalRatio(c[n-1]), 0.95, 1.05)
					assertInRange(t, "GC utilization", c[n-1].gcUtilization, 0.25, 0.30)
				}
			},
		},
		{
			name:          "JitterAlloc",
			gcPercent:     100,
			memoryLimit:   math.MaxInt64,
			globalsBytes:  32 << 10,
			nCores:        8,
			allocRate:     pacerRandom(13, 0xf).offset(132),
			scanRate:      pacerConst(1024.0),
			growthRate:    pacerConst(2.0).sum(pacerRamp(-1.0, 12), pacerRandom(0.01, 0xe)),
			scannableFrac: pacerConst(1.0),
			stackBytes:    pacerConst(8192),
			length:        50,
			checker: func(t *testing.T, c []cycleResult) {
				if n := len(c); n > 12 {
					assertInRange(t, "goal ratio", goalRatio(c[n-1]), 0.95, 1.025)
					assertInRange(t, "GC utilization", c[n-1].gcUtilization, 0.25, 0.275)
				}
			},
		},
		{
			name:          "MaintainMemoryLimitNoGCPercent",
			gcPercent:     -1,
			memoryLimit:   512 << 20,
			globalsBytes:  32 << 10,
			nCores:        8,
			allocRate:     pacerConst(33.0),
			scanRate:      pacerConst(1024.0),
			growthRate:    pacerConst(3.0).sum(pacerRamp(-2.0, 12)),
			scannableFrac: pacerConst(1.0),
			stackBytes:    pacerConst(8192),
			length:        50,
			checker: func(t *testing.T, c []cycleResult) {
				assertMatchesGolden(t, c, go127MemLimitGolden)
				n := len(c)
				if want := applyMemLimitHeadroom(512 << 20); c[n-1].heapGoal != want {
					t.Errorf("heapGoal=%d want %d", c[n-1].heapGoal, want)
				}
				if n >= 25 {
					assertInEps(t, "GC utilization", c[n-1].gcUtilization, goRefGoalUtil, 0.005)
					assertInRange(t, "goal ratio", goalRatio(c[n-1]), 0.95, 1.05)
				}
			},
		},
	}

	const initialHeapBytes = 256 << 10
	const revisePeriod = 500 * time.Microsecond
	const rateConv = 1024 * float64(revisePeriod) / float64(time.Millisecond)

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			t.Parallel()
			g := newGoRefPacer(sc.gcPercent, sc.memoryLimit, goRefDefaultHeapMin)
			cl := startCPacerDriver(t, driverBin)
			st := cl.send(t, "INIT %d %d %d", sc.gcPercent, sc.memoryLimit, uint64(goRefDefaultHeapMin))
			assertPacerParity(t, "init", g, st)

			var bytesAllocatedBlackLast int64
			results := make([]cycleResult, 0, sc.length)

			for i := 0; i < sc.length; i++ {
				allocRate := sc.allocRate.minVal(0.0001)()
				scanRate := sc.scanRate.minVal(0.0001)()
				growthRate := sc.growthRate.minVal(0.0001)()
				scannableFrac := sc.scannableFrac.clamp(0, 1)()
				stackBytes := uint64(sc.stackBytes.quantize(2048).minVal(0)())

				trig, _ := g.trigger()
				if g.heapMarked > trig {
					trig = g.heapMarked
				}
				g.maxStackScan = stackBytes
				g.globalsScan = sc.globalsBytes
				g.heapLive = trig
				g.heapScan += uint64(int64(float64(trig-g.heapMarked) * scannableFrac))
				g.startCycle(0, sc.nCores)

				st = cl.send(t, "START_CYCLE %d %d %.17g %d", stackBytes, sc.globalsBytes, scannableFrac, sc.nCores)
				assertPacerParity(t, fmt.Sprintf("cycle %d start", i+1), g, st)

				var nextHeapMarked int64
				if i == 0 {
					nextHeapMarked = initialHeapBytes
				} else {
					nextHeapMarked = int64(float64(int64(g.heapMarked)-bytesAllocatedBlackLast) * growthRate)
				}
				globalsLeft := int64(sc.globalsBytes)
				stackLeft := int64(stackBytes)
				heapLeft := int64(float64(nextHeapMarked) * scannableFrac)

				doWork := func(work int64) (int64, int64, int64) {
					var deltas [3]int64
					for idx, left := range []*int64{&globalsLeft, &stackLeft, &heapLeft} {
						if *left == 0 {
							continue
						}
						if *left > work {
							deltas[idx] += work
							*left -= work
							work = 0
							break
						}
						deltas[idx] += *left
						work -= *left
						*left = 0
					}
					return deltas[0], deltas[1], deltas[2]
				}

				var gcDuration, assistTime, bytesAllocatedBlack int64
				step := 0
				for heapLeft+stackLeft+globalsLeft > 0 {
					step++
					assistRatio := g.assistWorkPerByte
					utilization := assistRatio * allocRate / (assistRatio*allocRate + scanRate)
					if utilization < goRefBGUtil {
						utilization = goRefBGUtil
					}
					bytesScanned := int64(scanRate * rateConv * float64(sc.nCores) * utilization)
					bytesAllocated := int64(allocRate * rateConv * float64(sc.nCores) * (1 - utilization))
					gScanned, sScanned, hScanned := doWork(bytesScanned)

					actualElapsed := revisePeriod
					actualAllocated := bytesAllocated
					if actualScanned := gScanned + sScanned + hScanned; actualScanned < bytesScanned {
						actualElapsed = time.Duration(float64(actualScanned) * float64(revisePeriod) / (scanRate * rateConv * float64(sc.nCores) * utilization))
						actualAllocated = int64(allocRate * rateConv * float64(actualElapsed) / float64(revisePeriod) * float64(sc.nCores) * (1 - utilization))
					}

					dScan := int64(float64(actualAllocated) * scannableFrac)
					g.heapLive = uint64(int64(g.heapLive) + actualAllocated)
					g.heapScan = uint64(int64(g.heapScan) + dScan)
					g.heapScanWork += hScanned
					g.stackScanWork += sScanned
					g.globalsScanWork += gScanned
					g.revise()

					st = cl.send(t, "REVISE %d %d %d %d %d", actualAllocated, dScan, hScanned, sScanned, gScanned)
					assertPacerParity(t, fmt.Sprintf("cycle %d revise %d", i+1, step), g, st)

					assistTime += int64(float64(actualElapsed) * float64(sc.nCores) * (utilization - goRefBGUtil))
					gcDuration += int64(actualElapsed)
					bytesAllocatedBlack += actualAllocated
				}

				res := cycleResult{
					heapLive:      st.heapMarked,
					heapTrigger:   st.triggered,
					heapPeak:      st.heapLive,
					heapGoal:      st.goal,
					gcUtilization: float64(assistTime)/(float64(gcDuration)*float64(sc.nCores)) + goRefBGUtil,
				}
				results = append(results, res)
				sc.checker(t, results)

				bytesMarked := uint64(nextHeapMarked + bytesAllocatedBlack)
				g.assistTime = assistTime
				g.endCycle(gcDuration, sc.nCores)
				g.resetLive(bytesMarked)
				g.commit(false)

				st = cl.send(t, "END_CYCLE %d %d %d %d 0", bytesMarked, assistTime, gcDuration, sc.nCores)
				assertPacerParity(t, fmt.Sprintf("cycle %d end", i+1), g, st)

				bytesAllocatedBlackLast = bytesAllocatedBlack
			}
		})
	}
}

func TestHybridGCPacerEdgeCases(t *testing.T) {
	driverBin := buildCPacerDriver(t)

	t.Run("GOGCZeroAndOffTransitions", func(t *testing.T) {
		g := newGoRefPacer(0, math.MaxInt64, goRefDefaultHeapMin)
		cl := startCPacerDriver(t, driverBin)
		st := cl.send(t, "INIT 0 %d %d", int64(math.MaxInt64), uint64(goRefDefaultHeapMin))
		assertPacerParity(t, "gogc=0 init", g, st)
		if st.trigger != 0 || st.goal != 0 {
			t.Fatalf("gogc=0 expected trigger=0 goal=0, got trigger=%d goal=%d", st.trigger, st.goal)
		}

		g.setGCPercent(-1)
		g.commit(true)
		st = cl.send(t, "SET_GOGC -1 1")
		assertPacerParity(t, "gogc=-1", g, st)

		g.setGCPercent(100)
		g.commit(true)
		st = cl.send(t, "SET_GOGC 100 1")
		assertPacerParity(t, "gogc=100", g, st)
	})

	t.Run("MemoryLimitOverageAndNonHeapPressure", func(t *testing.T) {
		limit := int64(128 << 20)
		g := newGoRefPacer(100, limit, goRefDefaultHeapMin)
		cl := startCPacerDriver(t, driverBin)
		st := cl.send(t, "INIT 100 %d %d", limit, uint64(goRefDefaultHeapMin))
		assertPacerParity(t, "memlimit init", g, st)

		// Overage: mappedReady exceeds memoryLimit by 16 MiB.
		g.mappedReady = 144 << 20
		g.heapFree = 16 << 20
		g.heapAlloc = 64 << 20
		st = cl.send(t, "SET_MEM_STATS %d %d %d", g.mappedReady, g.heapFree, g.heapAlloc)
		assertPacerParity(t, "memlimit overage", g, st)

		// Extreme non-heap pressure: nonHeapMemory + overage >= memoryLimit -> falls back to heapMarked.
		g.mappedReady = 256 << 20
		g.heapFree = 0
		g.heapAlloc = 16 << 20
		st = cl.send(t, "SET_MEM_STATS %d %d %d", g.mappedReady, g.heapFree, g.heapAlloc)
		assertPacerParity(t, "memlimit non-heap pressure", g, st)
	})

	t.Run("ZeroExpectedScanAndThreadOversubscriptionSafe", func(t *testing.T) {
		g := newGoRefPacer(100, math.MaxInt64, goRefDefaultHeapMin)
		cl := startCPacerDriver(t, driverBin)
		st := cl.send(t, "INIT 100 %d %d", int64(math.MaxInt64), uint64(goRefDefaultHeapMin))
		assertPacerParity(t, "init", g, st)

		// Start with globals=0, stacks=0 so scanWorkExpected == 0 on first cycle.
		trig, _ := g.trigger()
		g.maxStackScan = 0
		g.globalsScan = 0
		g.heapLive = trig
		g.heapScan += trig
		g.startCycle(0, 4)
		st = cl.send(t, "START_CYCLE 0 0 1.0 4")
		assertPacerParity(t, "zero expected start", g, st)

		g.heapLive += 1 << 20
		g.heapScan += 1 << 20
		g.heapScanWork += 512 << 10
		g.revise()
		st = cl.send(t, "REVISE %d %d %d 0 0", 1<<20, 1<<20, 512<<10)
		assertPacerParity(t, "zero expected revise", g, st)

		// Simulate 1:1 thread oversubscription where assistTime > elapsed * procs.
		elapsed := int64(10 * time.Millisecond)
		assistTime := int64(80 * time.Millisecond)
		g.assistTime = assistTime
		g.endCycle(elapsed, 4)
		g.resetLive(4 << 20)
		g.commit(true)
		st = cl.send(t, "END_CYCLE %d %d %d 4 1", uint64(4<<20), assistTime, elapsed)
		assertPacerParity(t, "oversubscribed end", g, st)
		if st.consMark <= 0 || math.IsNaN(st.consMark) || math.IsInf(st.consMark, 0) {
			t.Fatalf("expected finite positive consMark under oversubscription, got %v", st.consMark)
		}
	})
}

func TestHybridGCPacerRuntimeWiring(t *testing.T) {
	if !isHybridGCSupportedTarget(runtime.GOOS, runtime.GOARCH) {
		t.Skip("requires a supported native HybridGC target")
	}
	binary := filepath.Join(t.TempDir(), "pacer-runtime")
	args := []string{
		"-O2", "-std=c11", "-pthread",
		"-I../../runtime/internal/clite/hybridgc/_wrap",
		"testdata/hybridgc/pacer_runtime.c",
		"-o", binary,
	}
	if runtime.GOOS == "linux" {
		args = append(args, "-ldl", "-lm")
	}
	if output, err := exec.CommandContext(t.Context(), "clang", args...).CombinedOutput(); err != nil {
		t.Fatalf("build pacer runtime wiring test: %v\n%s", err, output)
	}
	if output, err := exec.CommandContext(t.Context(), binary).CombinedOutput(); err != nil {
		t.Fatalf("run pacer runtime wiring test: %v\n%s", err, output)
	}
}
