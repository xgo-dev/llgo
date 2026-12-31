//go:build !net && !crypto

package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	mrand "math/rand"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

func testCore() {
	// os.Stdout / os.Stderr / os.Args / os.Getenv
	_, err1 := os.Stdout.WriteString("STDLIB os PASS: stdout write\n")
	_, err2 := os.Stderr.WriteString("STDLIB os-stderr probe\n")
	check("os.stdout", err1 == nil && err2 == nil, "stdout+stderr write ok")
	// os.Args is not populated on the bare-metal profile (there is no argv
	// to parse): the stdlib gives the zero-value empty slice.
	if len(os.Args) == 0 {
		println("STDLIB os.args NOTE: os.Args is empty on baremetal (len=0)")
	} else {
		check("os.args", true, fmt.Sprintf("os.Args=%q len=%d", os.Args, len(os.Args)))
	}
	check("os.getenv", os.Getenv("HOME") == "", fmt.Sprintf("os.Getenv(HOME)=%q", os.Getenv("HOME")))

	// sort
	s := []int{5, 3, 9, 1, 7, 2}
	sort.Ints(s)
	ss := []string{"pear", "apple", "fig"}
	sort.Strings(ss)
	check("sort", s[0] == 1 && s[5] == 9 && ss[0] == "apple", fmt.Sprintf("ints=%v strs=%v", s, ss))

	// math/rand: deterministic for a fixed seed (seed 1 -> Intn(100) == 81)
	r := mrand.New(mrand.NewSource(1))
	r1 := r.Intn(100)
	r2 := r.Intn(100)
	check("math/rand", r1 == 81, fmt.Sprintf("Intn(100)=%d,%d", r1, r2))
}

func testStrings() {
	check("strings", strings.ToUpper("abc") == "ABC" && strings.Contains("hello", "ell") &&
		strings.Join(strings.Split("a,b,c", ","), "-") == "a-b-c" &&
		strings.ReplaceAll("aXbXc", "X", "") == "abc", "ToUpper/Contains/Split/Join/ReplaceAll")

	var buf bytes.Buffer
	w := bufio.NewWriter(&buf)
	fmt.Fprintf(w, "x=%d\n", 42)
	w.Flush()
	line, _ := bufio.NewReader(strings.NewReader(buf.String())).ReadString('\n')
	rest, err := io.ReadAll(io.LimitReader(strings.NewReader("abcdef"), 3))
	check("bufio/bytes/io", strings.TrimSpace(line) == "x=42" && string(rest) == "abc",
		fmt.Sprintf("line=%q readall=%q err=%v", line, rest, err))

	n, err := strconv.Atoi("123")
	q := strconv.Quote("a\"b")
	check("strconv", n == 123 && err == nil && q == `"a\"b"` && strconv.Itoa(-7) == "-7",
		fmt.Sprintf("Atoi=%d Quote=%s", n, q))
}

func testTime() {
	t0 := time.Now()
	time.Sleep(20 * time.Millisecond)
	d := time.Since(t0)
	tp, err := time.Parse(time.RFC3339, "2020-01-02T03:04:05Z")
	ds := time.Duration(5 * time.Second).String()
	check("time", d >= 15*time.Millisecond && err == nil && tp.Year() == 2020 && ds == "5s",
		fmt.Sprintf("sleep saw %v, now.year=%d, parse=%v err=%v", d, t0.Year(), tp.Format("2006-01-02"), err))
}

func testRegexp() {
	re := regexp.MustCompile(`^a(\d+)b$`)
	m := re.FindStringSubmatch("a123b")
	rep := regexp.MustCompile(`\d+`).ReplaceAllString("x1y22z", "#")
	check("regexp", len(m) == 2 && m[1] == "123" && rep == "x#y#z", fmt.Sprintf("sub=%v rep=%s", m, rep))
}

func testFlagLog() {
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	n := fs.Int("n", 7, "")
	verbose := fs.Bool("v", false, "")
	if err := fs.Parse([]string{"-n", "9", "-v"}); err != nil {
		check("flag", false, err.Error())
	} else {
		check("flag", *n == 9 && *verbose, fmt.Sprintf("-n=%d -v=%v", *n, *verbose))
	}

	var lb bytes.Buffer
	log.SetOutput(&lb)
	log.SetFlags(0)
	log.Println("logged-line")
	check("log", lb.String() == "logged-line\n", fmt.Sprintf("log=%q", lb.String()))
}

func testJSON() {
	type item struct {
		Name  string   `json:"name"`
		Count int      `json:"count"`
		Tags  []string `json:"tags,omitempty"`
	}
	in := item{Name: "go", Count: 3, Tags: []string{"esp", "c3"}}
	b, err := json.Marshal(in)
	if err != nil {
		check("encoding/json", false, err.Error())
		return
	}
	var out item
	err = json.Unmarshal(b, &out)
	check("encoding/json", err == nil && out.Name == "go" && out.Count == 3 && len(out.Tags) == 2 && len(b) == 43,
		fmt.Sprintf("json=%s err=%v", b, err))
}
