package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"syscall"
)

// sandboxCheckArg runs the sandbox check instead of the browser. The
// orchestrator starts a short-lived container with it, under the browser
// containers' exact settings, to find an AppArmor profile Chromium's
// sandbox works under (see internal/docker). sandboxNestedArg is the
// check's second half, run inside Chromium's network namespace.
const (
	sandboxCheckArg  = "sandbox-check"
	sandboxNestedArg = "sandbox-check-nested"
)

// sandboxCheck checks what the browser will do: Chromium's sandbox
// nested in Chromium's own user and network namespace (netns.go), set up
// as for the browser, veth and all. Where that namespace can't be made,
// the browser runs Chromium on the container's network instead, so the
// check checks its sandbox there, and says so in note. A namespace that
// is made but where the sandbox then fails is a failure: Chromium would
// start in it, and abort.
func sandboxCheck() (note string, err error) {
	cmd := exec.Command("/proc/self/exe", sandboxNestedArg)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	link, err := inNetns(cmd)
	if err != nil {
		return "", err
	}
	defer link.close()
	exited, helper, err := procs.startPid(cmd)
	link.started()
	if err == nil {
		var ln net.Listener
		if ln, _, err = link.ready(context.Background(), netnsReadyTimeout); err == nil {
			_ = ln.Close()
			if ws := <-exited; ws.ExitStatus() != 0 {
				return "", fmt.Errorf("inside Chromium's network namespace, the sandbox's test process failed: %s", describe(ws))
			}
			return "", nil
		}
		_ = syscall.Kill(helper, syscall.SIGKILL)
		<-exited
	}
	note = fmt.Sprintf("Chromium can't have a network namespace of its own here (%v), so it runs on the container's network; checked its sandbox there", err)
	return note, chromiumSandboxCheck()
}

// chromiumSandboxCheck does what Chromium's sandbox needs from the
// kernel: a child in new user, PID and network namespaces that then
// chroots, which takes a capability inside its namespace. Creating the
// namespace isn't enough: under Ubuntu's user namespace restriction an
// unconfined process gets one without capabilities ("No usable
// sandbox!"), while Docker's AppArmor profile under AppArmor 4 refuses it
// outright (EACCES).
func chromiumSandboxCheck() error {
	cmd := exec.Command("/bin/true")
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWPID | syscall.CLONE_NEWNET,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
		Chroot:      "/",
	}
	exited, err := procs.start(cmd)
	if err != nil {
		return fmt.Errorf("can't create the sandbox's namespaces: %w", err)
	}
	if ws := <-exited; ws.ExitStatus() != 0 {
		return fmt.Errorf("the sandbox's test process failed: %s", describe(ws))
	}
	return nil
}

// runSandboxCheck prints the check's result as the container's last log
// line, and exits non-zero on failure.
func runSandboxCheck() int {
	note, err := sandboxCheck()
	if err != nil {
		fmt.Println("sandbox-check: failed:", err)
		return 1
	}
	if note != "" {
		fmt.Println("sandbox-check: ok;", note)
		return 0
	}
	fmt.Println("sandbox-check: ok")
	return 0
}

// runSandboxNested is the check's second half, in Chromium's place.
func runSandboxNested() int {
	if err := chromiumSandboxCheck(); err != nil {
		fmt.Fprintln(os.Stderr, "sandbox-check-nested:", err)
		return 1
	}
	return 0
}
