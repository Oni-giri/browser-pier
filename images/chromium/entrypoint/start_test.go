package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

// startCalls records what startChromium tried.
type startCalls struct {
	own, plain, settle int
	ownErr, settleErr  error
}

func (s *startCalls) start(ctx context.Context, log *slog.Logger) (*chromium, error) {
	return startChromium(ctx, log,
		func() (*chromium, error) {
			s.own++
			if s.ownErr != nil {
				return nil, s.ownErr
			}
			return &chromium{network: netnsStatus{OwnNamespace: true}}, nil
		},
		func() (*chromium, error) { s.plain++; return &chromium{}, nil },
		func() error { s.settle++; return s.settleErr })
}

func TestStartChromiumInItsOwnNamespace(t *testing.T) {
	var s startCalls
	c, err := s.start(context.Background(), slog.New(slog.DiscardHandler))
	if err != nil || !c.network.OwnNamespace || c.network.Warning != "" {
		t.Fatalf("start = %+v, %v", c, err)
	}
	if s.plain != 0 || s.settle != 0 {
		t.Errorf("also started on the container's network: %+v", s)
	}
}

// A host that can't make the namespace gets Chromium as before: on the
// container's network once it has settled, with one warning saying why.
func TestStartChromiumFallsBackWhereTheHostCant(t *testing.T) {
	s := startCalls{ownErr: errors.New("netns helper: create veth eth0/eth1: operation not supported")}
	var logs bytes.Buffer
	c, err := s.start(context.Background(), slog.New(slog.NewTextHandler(&logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if s.own != 1 || s.settle != 1 || s.plain != 1 {
		t.Errorf("tried %+v, want the namespace, then the container's network once settled", s)
	}
	if c.network.OwnNamespace || !strings.Contains(c.network.Warning, "container's network") ||
		!strings.Contains(c.network.Warning, "forwarder") || !strings.HasSuffix(c.network.Warning, "create veth eth0/eth1: operation not supported") {
		t.Errorf("network = %+v", c.network)
	}
	if n := strings.Count(logs.String(), "level=WARN"); n != 1 || !strings.Contains(logs.String(), "operation not supported") {
		t.Errorf("%d warnings, want 1 with the reason:\n%s", n, logs.String())
	}
}

// A stop during the attempt ends startup: no second Chromium.
func TestStartChromiumStopDuringSetupEndsStartup(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s := startCalls{ownErr: context.Canceled}
	c, err := s.start(ctx, slog.New(slog.DiscardHandler))
	if err == nil || c != nil || !strings.Contains(err.Error(), "stopped during startup") {
		t.Fatalf("start = %+v, %v; want stopped during startup", c, err)
	}
	if s.settle != 0 || s.plain != 0 {
		t.Errorf("fell back during a stop: %+v", s)
	}
}

// The network not settling for a stop ends startup too.
func TestStartChromiumFallbackStopsWithTheSettle(t *testing.T) {
	s := startCalls{ownErr: errors.New("no veth"), settleErr: errors.New("network: stopped during startup")}
	if _, err := s.start(context.Background(), slog.New(slog.DiscardHandler)); err == nil || s.plain != 0 {
		t.Fatalf("start = %v, plain tried %d times", err, s.plain)
	}
}
