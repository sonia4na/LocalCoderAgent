//go:build windows

// Command conpty drives a program inside a Windows pseudo console so that
// interactive terminal behaviour can be exercised from a script.
//
//	conpty [-cols 100] [-rows 30] [-timeout 120s] -script steps.txt -- prog args...
//
// Script lines: "send TEXT" (supports \r \n \t \e \xNN \\), "wait TEXT [seconds]"
// (waits for TEXT in output produced since the previous wait), "sleep MS",
// "dump" (prints the output so far, escape sequences removed), "tail N" (last N lines with a timestamp).
package main

import (
	"bufio"
	"flag"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var ansi = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(\x07|\x1b\\)|\x1b[()][A-Za-z0-9]|\x1b[=>]`)

type capture struct {
	mu  sync.Mutex
	raw []byte
}

func (c *capture) text() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := ansi.ReplaceAllString(string(c.raw), "")
	return strings.ReplaceAll(s, "\r", "")
}

func unescape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 >= len(s) {
			b.WriteByte(s[i])
			continue
		}
		i++
		switch s[i] {
		case 'r':
			b.WriteByte('\r')
		case 'n':
			b.WriteByte('\n')
		case 't':
			b.WriteByte('\t')
		case 'e':
			b.WriteByte(0x1b)
		case '\\':
			b.WriteByte('\\')
		case 'x':
			if i+2 < len(s) {
				if v, err := strconv.ParseUint(s[i+1:i+3], 16, 8); err == nil {
					b.WriteByte(byte(v))
					i += 2
					continue
				}
			}
			b.WriteString(`\x`)
		default:
			b.WriteByte('\\')
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

func main() {
	cols := flag.Int("cols", 100, "columns")
	rows := flag.Int("rows", 30, "rows")
	timeout := flag.Duration("timeout", 120*time.Second, "overall timeout")
	script := flag.String("script", "", "script file")
	flag.Parse()
	if *script == "" || flag.NArg() == 0 {
		fmt.Fprintln(os.Stderr, "usage: conpty -script steps.txt -- prog args...")
		os.Exit(2)
	}
	if err := run(*cols, *rows, *timeout, *script, flag.Args()); err != nil {
		fmt.Fprintln(os.Stderr, "conpty:", err)
		os.Exit(1)
	}
}

func run(cols, rows int, timeout time.Duration, script string, argv []string) error {
	steps, err := os.ReadFile(script)
	if err != nil {
		return err
	}

	var inR, inW, outR, outW windows.Handle
	if err := windows.CreatePipe(&inR, &inW, nil, 0); err != nil {
		return err
	}
	if err := windows.CreatePipe(&outR, &outW, nil, 0); err != nil {
		return err
	}
	var pc windows.Handle
	size := windows.Coord{X: int16(cols), Y: int16(rows)}
	if err := windows.CreatePseudoConsole(size, inR, outW, 0, &pc); err != nil {
		return fmt.Errorf("CreatePseudoConsole: %w", err)
	}
	windows.CloseHandle(inR)
	windows.CloseHandle(outW)

	attrs, err := windows.NewProcThreadAttributeList(1)
	if err != nil {
		return err
	}
	defer attrs.Delete()
	const pseudoConsoleAttr = 0x00020016
	// The attribute value is the HPCON handle itself, not a pointer to it.
	hpc := *(*unsafe.Pointer)(unsafe.Pointer(&pc))
	if err := attrs.Update(pseudoConsoleAttr, hpc, unsafe.Sizeof(pc)); err != nil {
		return err
	}
	si := windows.StartupInfoEx{ProcThreadAttributeList: attrs.List()}
	si.Cb = uint32(unsafe.Sizeof(si))
	// Without this the child inherits our (possibly redirected) standard handles
	// instead of the pseudo console.
	si.Flags |= windows.STARTF_USESTDHANDLES

	// The shell that started us may have turned Ctrl+C off; children inherit that setting.
	syscall.NewLazyDLL("kernel32.dll").NewProc("SetConsoleCtrlHandler").Call(0, 0)

	cl, err := windows.UTF16PtrFromString(strings.Join(quoteAll(argv), " "))
	if err != nil {
		return err
	}
	var pi windows.ProcessInformation
	err = windows.CreateProcess(nil, cl, nil, nil, false, windows.EXTENDED_STARTUPINFO_PRESENT, nil, nil, &si.StartupInfo, &pi)
	if err != nil {
		return fmt.Errorf("CreateProcess: %w", err)
	}
	defer windows.CloseHandle(pi.Process)
	defer windows.CloseHandle(pi.Thread)

	in := os.NewFile(uintptr(inW), "conpty-in")
	out := os.NewFile(uintptr(outR), "conpty-out")
	cap := &capture{}
	go func() {
		buf := make([]byte, 8192)
		for {
			n, err := out.Read(buf)
			if n > 0 {
				cap.mu.Lock()
				cap.raw = append(cap.raw, buf[:n]...)
				cap.mu.Unlock()
				if strings.Contains(string(buf[:n]), "\x1b[6n") {
					in.WriteString("\x1b[1;1R")
				}
			}
			if err != nil {
				return
			}
		}
	}()

	deadline := time.Now().Add(timeout)
	begin := time.Now()
	mark := 0
	sc := bufio.NewScanner(strings.NewReader(string(steps)))
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	failed := false
	for sc.Scan() && !failed {
		line := strings.TrimRight(sc.Text(), "\r")
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#") {
			continue
		}
		verb, rest, _ := strings.Cut(line, " ")
		switch verb {
		case "send":
			in.WriteString(unescape(rest))
		case "sleep":
			ms, _ := strconv.Atoi(strings.TrimSpace(rest))
			time.Sleep(time.Duration(ms) * time.Millisecond)
		case "dump":
			fmt.Println(cap.text())
		case "tail":
			n, _ := strconv.Atoi(strings.TrimSpace(rest))
			lines := strings.Split(strings.TrimRight(cap.text(), "\n"), "\n")
			if n > len(lines) {
				n = len(lines)
			}
			fmt.Printf("[tail %s, %d lines total]\n%s\n", time.Since(begin).Round(100*time.Millisecond), len(lines), strings.Join(lines[len(lines)-n:], "\n"))
		case "wait":
			want, secs := rest, 60
			if i := strings.LastIndex(rest, " "); i > 0 {
				if v, err := strconv.Atoi(rest[i+1:]); err == nil {
					want, secs = rest[:i], v
				}
			}
			want = unescape(want)
			limit := time.Now().Add(time.Duration(secs) * time.Second)
			if limit.After(deadline) {
				limit = deadline
			}
			found := false
			for time.Now().Before(limit) {
				t := cap.text()
				if mark > len(t) {
					mark = 0
				}
				if i := strings.Index(t[mark:], want); i >= 0 {
					mark += i + len(want)
					found = true
					break
				}
				time.Sleep(50 * time.Millisecond)
			}
			if !found {
				fmt.Fprintf(os.Stderr, "conpty: timed out waiting for %q\n", want)
				failed = true
			}
		default:
			return fmt.Errorf("unknown step %q", verb)
		}
	}

	ev, _ := windows.WaitForSingleObject(pi.Process, 3000)
	exited := ev == windows.WAIT_OBJECT_0
	if !exited {
		windows.TerminateProcess(pi.Process, 1)
	}
	var code uint32
	windows.GetExitCodeProcess(pi.Process, &code)
	windows.ClosePseudoConsole(pc)
	time.Sleep(200 * time.Millisecond)
	fmt.Println(cap.text())
	fmt.Printf("---\nexited=%v code=%d\n", exited, code)
	if failed {
		return fmt.Errorf("script failed")
	}
	return nil
}

func quoteAll(a []string) []string {
	out := make([]string, len(a))
	for i, s := range a {
		out[i] = syscall.EscapeArg(s)
	}
	return out
}
