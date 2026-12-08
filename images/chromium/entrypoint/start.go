package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os/exec"
	"syscall"
	"time"
)

// chromium is Chromium started, and how to reach it.
type chromium struct {
	proc  *process // what to stop: Chromium, or the namespace's helper, its parent
	pid   int      // Chromium's own
	fatal *fatalLine
	cdp   *http.Client // what talks to its CDP port
	// network is what GET /network says.
	network netnsStatus
	close   func() // releases what the start holds, once Chromium has exited
}

// netnsStatus says whether Chromium has its own network namespace, and if
// not why: the warning the orchestrator logs.
type netnsStatus struct {
	OwnNamespace bool   `json:"own_namespace"`
	Warning      string `json:"warning,omitempty"`
}

// netnsReadyTimeout is how long the helper gets to set the namespace up
// and start Chromium.
const netnsReadyTimeout = 10 * time.Second

// startChromium starts Chromium in its own network namespace (own, see
// netns.go). Where the host can't make one, it starts Chromium as before,
// on the container's network (plain) once that has settled, and says why
// in the result's warning; a stop during the attempt ends startup
// instead. Either way Chromium's only way out is the forwarder.
func startChromium(ctx context.Context, log *slog.Logger, own, plain func() (*chromium, error), settle func() error) (*chromium, error) {
	c, err := own()
	if err == nil {
		return c, nil
	}
	warning, err := netnsFallback(ctx, err)
	if err != nil {
		return nil, err
	}
	log.Warn(warning)
	if err := settle(); err != nil {
		return nil, err
	}
	if c, err = plain(); err != nil {
		return nil, err
	}
	c.network.Warning = warning
	return c, nil
}

// netnsFallback is what a namespace that couldn't be made means: during a
// stop, the end of startup; otherwise Chromium starts on the container's
// network, with this warning.
func netnsFallback(ctx context.Context, err error) (warning string, _ error) {
	if ctx.Err() != nil {
		return "", errors.New("stopped during startup")
	}
	return "Chromium couldn't get a network namespace of its own, so it runs on the container's network, still going out only through the forwarder; " +
		"a compromised browser process could reach the container's network directly: " + err.Error(), nil
}

// startInNetns starts cmd, Chromium, in its own network namespace, the
// forwarder serving the listener the helper passes out.
func startInNetns(ctx context.Context, log *slog.Logger, cmd *exec.Cmd, fwd *forwarder) (*chromium, error) {
	fatal, err := watchFatal(cmd, func(msg string) { log.Warn(msg) })
	if err != nil {
		return nil, err
	}
	link, err := inNetns(cmd)
	if err != nil {
		fatal.started(0)
		return nil, err
	}
	helper, err := spawn(cmd)
	link.started()
	if err != nil {
		fatal.started(0)
		link.close()
		return nil, fmt.Errorf("start the network namespace's helper: %w", err)
	}
	ln, pid, err := link.ready(ctx, netnsReadyTimeout)
	if err != nil {
		// Chromium, if it got as far as starting, dies with its parent.
		helper.stop(syscall.SIGKILL, 5*time.Second)
		fatal.started(0)
		link.close()
		return nil, err
	}
	helper.inner = pid
	fatal.started(pid)
	go fwd.serve(ln)
	log.Info("Chromium is in its own network namespace", "pid", pid, "helper", helper.pid)
	return &chromium{proc: helper, pid: pid, fatal: fatal, cdp: newCDPClient(link.dial), network: netnsStatus{OwnNamespace: true},
		close: func() {
			_ = ln.Close()
			link.close()
		}}, nil
}

// startOnContainerNetwork starts cmd, Chromium, as before there was a
// namespace: on the container's network, the forwarder listening on its
// loopback address.
func startOnContainerNetwork(log *slog.Logger, cmd *exec.Cmd, fwd *forwarder) (*chromium, error) {
	ln, err := net.Listen("tcp", forwarderAddr)
	if err != nil {
		return nil, fmt.Errorf("start the proxy forwarder: %w", err)
	}
	fatal, err := watchFatal(cmd, func(msg string) { log.Warn(msg) })
	if err != nil {
		_ = ln.Close()
		return nil, err
	}
	p, err := spawn(cmd)
	if err != nil {
		fatal.started(0)
		_ = ln.Close()
		return nil, err
	}
	fatal.started(p.pid)
	go fwd.serve(ln)
	return &chromium{proc: p, pid: p.pid, fatal: fatal, cdp: newCDPClient(nil), close: func() { _ = ln.Close() }}, nil
}
