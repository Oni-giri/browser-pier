package sessions

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"testing"

	"github.com/Oni-giri/browser-pier/internal/capture"
	"github.com/Oni-giri/browser-pier/internal/recording"
	"github.com/Oni-giri/browser-pier/internal/sessions/sessionstest"
)

func TestAgentControlInvariants(t *testing.T) {
	t.Run("orthogonal blocker refusal matrix across agent entry points", func(t *testing.T) {
		type expectations struct {
			attach       error
			pageLease    error
			readLease    error
			agentInput   error
			probeLease   error
			startCapture error
		}
		cases := []struct {
			name  string
			setup func(t *testing.T, f *fixture, id string) (teardown func())
			want  expectations
		}{
			{
				name:  "running clean allows all",
				setup: func(*testing.T, *fixture, string) func() { return func() {} },
				want:  expectations{},
			},
			{
				name: "human control blocks all agent operations",
				setup: func(t *testing.T, f *fixture, id string) func() {
					if err := f.m.TakeControl(id, AdminHolder); err != nil {
						t.Fatal(err)
					}
					return func() { f.m.ReleaseControl(id) }
				},
				want: expectations{
					attach:       ErrHumanDriving,
					pageLease:    ErrHumanDriving,
					readLease:    ErrHumanDriving,
					agentInput:   ErrHumanDriving,
					probeLease:   ErrHumanDriving,
					startCapture: ErrHumanDriving,
				},
			},
			{
				name: "needs help without human blocks all agent operations",
				setup: func(t *testing.T, f *fixture, id string) func() {
					epoch, err := f.m.OpenHelp(id)
					if err != nil {
						t.Fatal(err)
					}
					return func() {
						done, err := f.m.EndHandoff(id, epoch)
						if err != nil {
							t.Fatal(err)
						}
						if done != nil {
							<-done
						}
					}
				},
				want: expectations{
					attach:       ErrNotRunning,
					pageLease:    ErrHandedOver,
					readLease:    ErrHandedOver,
					agentInput:   ErrHumanDriving,
					probeLease:   ErrHandedOver,
					startCapture: ErrHandedOver,
				},
			},
			{
				name: "hold session blocks leases probes and capture start but not attach or agent input",
				setup: func(t *testing.T, f *fixture, id string) func() {
					rel, err := f.m.HoldSession(id)
					if err != nil {
						t.Fatal(err)
					}
					return rel
				},
				want: expectations{
					attach:       nil,
					pageLease:    ErrSessionHeld,
					readLease:    ErrSessionHeld,
					agentInput:   nil,
					probeLease:   ErrSessionHeld,
					startCapture: ErrSessionHeld,
				},
			},
			{
				name: "fill hold blocks all agent operations including attach and input",
				setup: func(t *testing.T, f *fixture, id string) func() {
					rel, err := f.m.FillHold(id)
					if err != nil {
						t.Fatal(err)
					}
					return rel
				},
				want: expectations{
					attach:       ErrFillHeld,
					pageLease:    ErrSessionHeld,
					readLease:    ErrSessionHeld,
					agentInput:   ErrFillHeld,
					probeLease:   ErrSessionHeld,
					startCapture: ErrSessionHeld,
				},
			},
			{
				name: "pause recording blocks probes only and lets capture start paused",
				setup: func(t *testing.T, f *fixture, id string) func() {
					res, err := f.m.PauseRecording(id)
					if err != nil {
						t.Fatal(err)
					}
					return res
				},
				want: expectations{
					attach:       nil,
					pageLease:    nil,
					readLease:    nil,
					agentInput:   nil,
					probeLease:   ErrProbePaused,
					startCapture: nil,
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				f, _, _, _, _ := captureFixture(t, true)
				s := f.start(f.m)
				ctx := context.Background()

				teardown := tc.setup(t, f, s.ID)
				defer teardown()

				_, relAttach, err := f.m.Attach(ctx, s.ID, "tok-a", "agent-a")
				if !errors.Is(err, tc.want.attach) {
					t.Errorf("Attach err = %v, want %v", err, tc.want.attach)
				}
				if relAttach != nil {
					relAttach()
				}

				ls, err := f.m.PageLease(ctx, s.ID, "tok-a")
				if !errors.Is(err, tc.want.pageLease) {
					t.Errorf("PageLease err = %v, want %v", err, tc.want.pageLease)
				}
				if ls != nil {
					ls.Release()
				}

				rls, err := f.m.ReadLease(ctx, s.ID, "tok-a")
				if !errors.Is(err, tc.want.readLease) {
					t.Errorf("ReadLease err = %v, want %v", err, tc.want.readLease)
				}
				if rls != nil {
					rls.Release()
				}

				_, doneIn, err := f.m.AgentInput(ctx, s.ID, "tok-a")
				if !errors.Is(err, tc.want.agentInput) {
					t.Errorf("AgentInput err = %v, want %v", err, tc.want.agentInput)
				}
				if doneIn != nil {
					doneIn()
				}

				pr, err := f.m.ProbeLease(ctx, s.ID)
				if !errors.Is(err, tc.want.probeLease) {
					t.Errorf("ProbeLease err = %v, want %v", err, tc.want.probeLease)
				}
				if pr != nil {
					pr.Release()
				}

				_, err = f.m.StartCapture(ctx, s.ID, "tok-a", "agent-a", 10, nil)
				if !errors.Is(err, tc.want.startCapture) {
					t.Errorf("StartCapture err = %v, want %v", err, tc.want.startCapture)
				}
				if err == nil {
					if _, stopErr := f.m.StopCapture(s.ID, "tok-a", "stopped", false); stopErr != nil {
						t.Fatalf("StopCapture cleanup: %v", stopErr)
					}
				}
			})
		}
	})

	t.Run("agents remain blocked throughout releasing phase until fence and clipboard finish", func(t *testing.T) {
		f, _, _, _, _ := captureFixture(t, true)
		fenceEntered := make(chan struct{})
		fenceUnblock := make(chan struct{})
		clipEntered := make(chan struct{})
		clipUnblock := make(chan struct{})
		markFenceEntered := sync.OnceFunc(func() { close(fenceEntered) })
		unblockFence := sync.OnceFunc(func() { close(fenceUnblock) })
		markClipEntered := sync.OnceFunc(func() { close(clipEntered) })
		unblockClip := sync.OnceFunc(func() { close(clipUnblock) })
		t.Cleanup(unblockFence)
		t.Cleanup(unblockClip)

		mux := http.NewServeMux()
		mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
		mux.HandleFunc("POST /input/release", func(w http.ResponseWriter, r *http.Request) {
			markFenceEntered()
			select {
			case <-fenceUnblock:
			case <-r.Context().Done():
				return
			}
			sessionstest.AnswerLift(w, r)
		})
		mux.HandleFunc("DELETE /input/clipboard", func(w http.ResponseWriter, r *http.Request) {
			markClipEntered()
			select {
			case <-clipUnblock:
			case <-r.Context().Done():
				return
			}
			w.WriteHeader(http.StatusNoContent)
		})
		f.rt.Control = mux

		s := f.start(f.m)
		turn, err := f.m.TakeControlTurn(s.ID, AdminHolder)
		if err != nil {
			t.Fatal(err)
		}

		releaseDone := make(chan error, 1)
		go func() {
			_, err := f.m.ReleaseTurn(context.Background(), s.ID, turn)
			releaseDone <- err
		}()
		<-fenceEntered

		assertBlockedDuringRelease := func(stage string) {
			t.Helper()
			ctx := context.Background()
			if _, _, err := f.m.Attach(ctx, s.ID, "tok", "agent"); !errors.Is(err, ErrHumanDriving) {
				t.Fatalf("%s: Attach = %v, want ErrHumanDriving", stage, err)
			}
			if _, err := f.m.PageLease(ctx, s.ID, "tok"); !errors.Is(err, ErrHumanDriving) {
				t.Fatalf("%s: PageLease = %v, want ErrHumanDriving", stage, err)
			}
			if _, _, err := f.m.AgentInput(ctx, s.ID, "tok"); !errors.Is(err, ErrHumanDriving) {
				t.Fatalf("%s: AgentInput = %v, want ErrHumanDriving", stage, err)
			}
			if _, err := f.m.StartCapture(ctx, s.ID, "tok", "agent", 5, nil); !errors.Is(err, ErrHumanDriving) {
				t.Fatalf("%s: StartCapture = %v, want ErrHumanDriving", stage, err)
			}
			if err := f.m.TakeControl(s.ID, "other"); !errors.Is(err, ErrHumanDriving) {
				t.Fatalf("%s: concurrent TakeControl = %v, want ErrHumanDriving", stage, err)
			}
			if _, _, err := f.m.HumanInputTurn(s.ID, AdminHolder, turn); !errors.Is(err, ErrNotInControl) {
				t.Fatalf("%s: HumanInputTurn = %v, want ErrNotInControl", stage, err)
			}
			if f.m.HoldsTurn(s.ID, turn) || f.m.ControlledBy(s.ID, AdminHolder) {
				t.Fatalf("%s: turn should no longer report active control", stage)
			}
		}

		assertBlockedDuringRelease("while fencing")
		unblockFence()
		<-clipEntered
		assertBlockedDuringRelease("while emptying clipboard")
		unblockClip()

		if err := <-releaseDone; err != nil {
			t.Fatalf("ReleaseTurn: %v", err)
		}

		// Agents regain control once endReleaseLocked completes.
		ls, err := f.m.PageLease(context.Background(), s.ID, "tok")
		if err != nil {
			t.Fatalf("PageLease after release = %v", err)
		}
		gen := ls.Generation
		ls.Release()
		if _, done, err := f.m.AgentInputAt(context.Background(), s.ID, "tok", gen); err != nil {
			t.Fatalf("AgentInputAt(fresh gen) after release = %v", err)
		} else {
			done()
		}
	})

	t.Run("agents regain control only when all overlapping blockers clear", func(t *testing.T) {
		f, _, _, _, _ := captureFixture(t, true)
		s := f.start(f.m)
		ctx := context.Background()

		epoch, err := f.m.OpenHelp(s.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.m.TakeControlTurnByLink(s.ID, HandoffHolder("h1"), epoch); err != nil {
			t.Fatal(err)
		}
		relHold, err := f.m.HoldSession(s.ID)
		if err != nil {
			t.Fatal(err)
		}
		resPause, err := f.m.PauseRecording(s.ID)
		if err != nil {
			t.Fatal(err)
		}

		done, err := f.m.EndHandoff(s.ID, epoch)
		if err != nil {
			t.Fatal(err)
		}
		if done != nil {
			<-done
		}
		// Hold still blocks PageLease and ProbeLease.
		if _, err := f.m.PageLease(ctx, s.ID, "tok"); !errors.Is(err, ErrSessionHeld) {
			t.Fatalf("PageLease with hold active = %v, want ErrSessionHeld", err)
		}
		if _, err := f.m.ProbeLease(ctx, s.ID); !errors.Is(err, ErrSessionHeld) {
			t.Fatalf("ProbeLease with hold active = %v, want ErrSessionHeld", err)
		}

		relHold()
		// PageLease now succeeds, while PauseRecording still blocks ProbeLease.
		if ls, err := f.m.PageLease(ctx, s.ID, "tok"); err != nil {
			t.Fatalf("PageLease after hold released = %v", err)
		} else {
			ls.Release()
		}
		if _, err := f.m.ProbeLease(ctx, s.ID); !errors.Is(err, ErrProbePaused) {
			t.Fatalf("ProbeLease with PauseRecording active = %v, want ErrProbePaused", err)
		}

		resPause()
		if pr, err := f.m.ProbeLease(ctx, s.ID); err != nil {
			t.Fatalf("ProbeLease after all blockers cleared = %v", err)
		} else {
			pr.Release()
		}
	})
}

func TestCaptureAndRecordingGateInvariants(t *testing.T) {
	t.Run("capture and recording stay closed until fence clipboard and all blockers clear", func(t *testing.T) {
		f, _, _, _, _ := captureFixture(t, true)
		rec := newFakeRecorder()
		f.m.SetRecorder(rec, recording.NewStore(filepath.Join(f.dir, "recordings"), slog.New(slog.DiscardHandler)))
		p, err := f.m.Profiles().Get(context.Background(), "google")
		if err != nil {
			t.Fatal(err)
		}
		p.Record = true
		if _, err := f.m.Profiles().Update(context.Background(), p); err != nil {
			t.Fatal(err)
		}

		var (
			mu        sync.Mutex
			capEvents []string
		)
		noteCap := func(e string) {
			mu.Lock()
			capEvents = append(capEvents, e)
			mu.Unlock()
		}
		f.m.capGateHook = func(_ string, allow bool, why capture.Reason) {
			if allow {
				noteCap("cap:open")
			} else {
				noteCap("cap:closed:" + string(why))
			}
		}

		fenceEntered := make(chan struct{})
		fenceUnblock := make(chan struct{})
		clipEntered := make(chan struct{})
		clipUnblock := make(chan struct{})
		markFenceEntered := sync.OnceFunc(func() { close(fenceEntered) })
		unblockFence := sync.OnceFunc(func() { close(fenceUnblock) })
		markClipEntered := sync.OnceFunc(func() { close(clipEntered) })
		unblockClip := sync.OnceFunc(func() { close(clipUnblock) })
		t.Cleanup(unblockFence)
		t.Cleanup(unblockClip)

		mux := http.NewServeMux()
		mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
		mux.HandleFunc("POST /input/release", func(w http.ResponseWriter, r *http.Request) {
			noteCap("fenced")
			markFenceEntered()
			select {
			case <-fenceUnblock:
			case <-r.Context().Done():
				return
			}
			sessionstest.AnswerLift(w, r)
		})
		mux.HandleFunc("DELETE /input/clipboard", func(w http.ResponseWriter, r *http.Request) {
			noteCap("emptied")
			markClipEntered()
			select {
			case <-clipUnblock:
			case <-r.Context().Done():
				return
			}
			w.WriteHeader(http.StatusNoContent)
		})
		f.rt.Control = mux

		s := f.start(f.m)
		ctx := context.Background()

		// Start capture and an agent input so both capture and recording gates are open.
		if _, err := f.m.StartCapture(ctx, s.ID, "tok-a", "agent-a", 15, nil); err != nil {
			t.Fatal(err)
		}
		_, doneIn, err := f.m.AgentInput(ctx, s.ID, "tok-a")
		if err != nil {
			t.Fatal(err)
		}
		wantRecording(t, rec, s.ID, true, "")
		if active, paused, _ := f.m.CaptureState(s.ID); !active || paused {
			t.Fatalf("initial CaptureState = (%v, %v), want (true, false)", active, paused)
		}
		doneIn()

		// Stack overlapping blockers: NeedsHelp + Human + HoldSession + PauseRecording.
		epoch, err := f.m.OpenHelp(s.ID)
		if err != nil {
			t.Fatal(err)
		}
		wantRecording(t, rec, s.ID, false, recording.Handoff)
		if _, err := f.m.TakeControlTurnByLink(s.ID, HandoffHolder("h1"), epoch); err != nil {
			t.Fatal(err)
		}
		relHold, err := f.m.HoldSession(s.ID)
		if err != nil {
			t.Fatal(err)
		}
		resPause, err := f.m.PauseRecording(s.ID)
		if err != nil {
			t.Fatal(err)
		}

		// End handoff: NeedsHelp clears, human release begins (fencing -> clipboard).
		doneHandoff, err := f.m.EndHandoff(s.ID, epoch)
		if err != nil {
			t.Fatal(err)
		}
		if doneHandoff == nil {
			t.Fatal("EndHandoff returned nil done channel while helper had control")
		}
		<-fenceEntered
		wantRecording(t, rec, s.ID, false, recording.Person)
		if active, paused, _ := f.m.CaptureState(s.ID); !active || !paused {
			t.Fatalf("during fence: CaptureState = (%v, %v), want (true, true)", active, paused)
		}

		unblockFence()
		<-clipEntered
		wantRecording(t, rec, s.ID, false, recording.Person)
		if active, paused, _ := f.m.CaptureState(s.ID); !active || !paused {
			t.Fatalf("during clipboard clear: CaptureState = (%v, %v), want (true, true)", active, paused)
		}

		unblockClip()
		<-doneHandoff

		// Hand-back is done, but HoldSession and PauseRecording still hold gates closed.
		wantRecording(t, rec, s.ID, false, recording.Paused)
		if active, paused, _ := f.m.CaptureState(s.ID); !active || !paused {
			t.Fatalf("with hold+pause still set: CaptureState = (%v, %v), want (true, true)", active, paused)
		}

		// Release HoldSession: PauseRecording still keeps both gates closed.
		relHold()
		wantRecording(t, rec, s.ID, false, recording.Paused)
		if active, paused, _ := f.m.CaptureState(s.ID); !active || !paused {
			t.Fatalf("with pause still set: CaptureState = (%v, %v), want (true, true)", active, paused)
		}

		// Resume PauseRecording: capture gate opens now; recording stays idle until next agent action.
		resPause()
		if active, paused, _ := f.m.CaptureState(s.ID); !active || paused {
			t.Fatalf("after all blockers cleared: CaptureState = (%v, %v), want (true, false)", active, paused)
		}
		wantRecording(t, rec, s.ID, false, recording.Idle)

		// Next agent action reopens recording.
		ls, err := f.m.PageLease(ctx, s.ID, "tok-a")
		if err != nil {
			t.Fatal(err)
		}
		wantRecording(t, rec, s.ID, true, "")
		ls.Release()

		mu.Lock()
		got := slices.Clone(capEvents)
		mu.Unlock()
		want := []string{
			"cap:closed:handoff",
			"cap:closed:person",
			"fenced",
			"emptied",
			"cap:closed:held",
			"cap:closed:paused",
			"cap:open",
		}
		if !slices.Equal(got, want) {
			t.Fatalf("capture gate sequence = %v, want %v", got, want)
		}
	})

	t.Run("capture started during PauseRecording begins paused and opens on resume", func(t *testing.T) {
		f, _, _, _, _ := captureFixture(t, true)
		s := f.start(f.m)

		resume, err := f.m.PauseRecording(s.ID)
		if err != nil {
			t.Fatal(err)
		}
		info, err := f.m.StartCapture(context.Background(), s.ID, "tok-a", "agent-a", 10, nil)
		if err != nil {
			t.Fatalf("StartCapture during PauseRecording = %v", err)
		}
		if info.State != capture.StatePaused {
			t.Fatalf("initial CaptureInfo.State = %q, want %q", info.State, capture.StatePaused)
		}
		if active, paused, _ := f.m.CaptureState(s.ID); !active || !paused {
			t.Fatalf("CaptureState during PauseRecording = (%v, %v), want (true, true)", active, paused)
		}

		resume()
		if active, paused, _ := f.m.CaptureState(s.ID); !active || paused {
			t.Fatalf("CaptureState after resume = (%v, %v), want (true, false)", active, paused)
		}
	})
}

func TestStaleOperationInvariants(t *testing.T) {
	t.Run("stale AgentInputAt generation is rejected across direct takeover handoff and aborted take", func(t *testing.T) {
		f := newFixture(t)
		advance := f.clock()
		s := f.start(f.m)
		ctx := context.Background()

		readGen := func() uint64 {
			t.Helper()
			ls, err := f.m.ReadLease(ctx, s.ID, "tok")
			if err != nil {
				t.Fatalf("ReadLease: %v", err)
			}
			gen := ls.Generation
			ls.Release()
			return gen
		}

		gen0 := readGen()

		// 1. Direct TakeControl + ReleaseControl bumps generation.
		if err := f.m.TakeControl(s.ID, AdminHolder); err != nil {
			t.Fatal(err)
		}
		f.m.ReleaseControl(s.ID)
		if _, _, err := f.m.AgentInputAt(ctx, s.ID, "tok", gen0); !errors.Is(err, ErrPersonHadIt) {
			t.Fatalf("after direct takeover: AgentInputAt(gen0) = %v, want ErrPersonHadIt", err)
		}
		gen1 := readGen()
		if gen1 <= gen0 {
			t.Fatalf("generation did not advance: gen0=%d gen1=%d", gen0, gen1)
		}

		// 2. OpenHelp + EndHandoff without human takeover still bumps generation.
		epoch, err := f.m.OpenHelp(s.ID)
		if err != nil {
			t.Fatal(err)
		}
		if done, err := f.m.EndHandoff(s.ID, epoch); err != nil || done != nil {
			t.Fatalf("EndHandoff = (%v, %v)", done, err)
		}
		if _, _, err := f.m.AgentInputAt(ctx, s.ID, "tok", gen1); !errors.Is(err, ErrPersonHadIt) {
			t.Fatalf("after handoff without takeover: AgentInputAt(gen1) = %v, want ErrPersonHadIt", err)
		}
		gen2 := readGen()
		if gen2 <= gen1 {
			t.Fatalf("generation did not advance on handoff: gen1=%d gen2=%d", gen1, gen2)
		}

		// 3. Aborted TakeControl (untakeLocked on failed stop) keeps the bumped generation.
		inCtx, doneIn, err := f.m.AgentInputAt(ctx, s.ID, "tok", gen2)
		if err != nil {
			t.Fatal(err)
		}
		advance(takeOverAfter)
		takeErr := make(chan error, 1)
		go func() {
			_, err := f.m.TakeControlTurn(s.ID, AdminHolder)
			takeErr <- err
		}()
		<-inCtx.Done()

		f.rt.Mu.Lock()
		f.rt.StopErr = errors.New("stop failed")
		f.rt.BeforeStop = func(string) {
			doneIn()
			if err := <-takeErr; !errors.Is(err, ErrNotRunning) {
				t.Errorf("aborted TakeControlTurn = %v, want ErrNotRunning", err)
			}
		}
		f.rt.Mu.Unlock()
		if _, err := f.m.Stop(ctx, s.ID); err == nil {
			t.Fatal("expected Stop to fail")
		}
		f.rt.Mu.Lock()
		f.rt.StopErr = nil
		f.rt.BeforeStop = nil
		f.rt.Mu.Unlock()

		if _, _, err := f.m.AgentInputAt(ctx, s.ID, "tok", gen2); !errors.Is(err, ErrPersonHadIt) {
			t.Fatalf("after untakeLocked: AgentInputAt(gen2) = %v, want ErrPersonHadIt", err)
		}
		gen3 := readGen()
		if gen3 <= gen2 {
			t.Fatalf("generation rolled back after untakeLocked: gen2=%d gen3=%d", gen2, gen3)
		}
		if _, done, err := f.m.AgentInputAt(ctx, s.ID, "tok", gen3); err != nil {
			t.Fatalf("AgentInputAt(gen3) = %v", err)
		} else {
			done()
		}
	})

	t.Run("stale takeover release and input cannot affect a newer turn", func(t *testing.T) {
		f := newFixture(t)
		s := f.start(f.m)
		ctx := context.Background()

		turn1, err := f.m.TakeControlTurn(s.ID, AdminHolder)
		if err != nil {
			t.Fatal(err)
		}
		if ended, err := f.m.ReleaseTurn(ctx, s.ID, turn1); err != nil || !ended {
			t.Fatalf("ReleaseTurn(turn1) = (%v, %v), want (true, nil)", ended, err)
		}
		turn2, err := f.m.TakeControlTurn(s.ID, AdminHolder)
		if err != nil {
			t.Fatal(err)
		}
		if turn2 <= turn1 {
			t.Fatalf("turn2=%d <= turn1=%d", turn2, turn1)
		}

		// Stale turn1 operations are no-ops / refused and never disrupt turn2.
		if ended, err := f.m.ReleaseTurn(ctx, s.ID, turn1); err != nil || ended {
			t.Fatalf("stale ReleaseTurn(turn1) = (%v, %v), want (false, nil)", ended, err)
		}
		if f.m.HoldsTurn(s.ID, turn1) {
			t.Fatal("HoldsTurn(turn1) = true, want false")
		}
		if !f.m.HoldsTurn(s.ID, turn2) {
			t.Fatal("HoldsTurn(turn2) = false after stale ReleaseTurn(turn1)")
		}
		if _, _, err := f.m.HumanInputTurn(s.ID, AdminHolder, turn1); !errors.Is(err, ErrNotInControl) {
			t.Fatalf("stale HumanInputTurn(turn1) = %v, want ErrNotInControl", err)
		}
		if _, done, err := f.m.HumanInputTurn(s.ID, AdminHolder, turn2); err != nil {
			t.Fatalf("active HumanInputTurn(turn2) = %v", err)
		} else {
			done()
		}
		f.m.ReleaseControl(s.ID)
	})

	t.Run("stale handoff epoch cannot end or take control of a newer handoff", func(t *testing.T) {
		f := newFixture(t)
		s := f.start(f.m)

		epoch1, err := f.m.OpenHelp(s.ID)
		if err != nil {
			t.Fatal(err)
		}
		if done, err := f.m.EndHandoff(s.ID, epoch1); err != nil || done != nil {
			t.Fatalf("EndHandoff(epoch1) = (%v, %v)", done, err)
		}

		epoch2, err := f.m.OpenHelp(s.ID)
		if err != nil {
			t.Fatal(err)
		}
		if epoch2 <= epoch1 {
			t.Fatalf("epoch2=%d <= epoch1=%d", epoch2, epoch1)
		}

		// Zero and stale epoch1 are rejected without disturbing epoch2.
		for _, bad := range []uint64{0, epoch1} {
			if _, err := f.m.TakeControlTurnByLink(s.ID, HandoffHolder("stale"), bad); !errors.Is(err, ErrHandoffEnded) {
				t.Fatalf("TakeControlTurnByLink(epoch=%d) = %v, want ErrHandoffEnded", bad, err)
			}
			if _, err := f.m.EndHandoff(s.ID, bad); !errors.Is(err, ErrHandoffEnded) {
				t.Fatalf("EndHandoff(epoch=%d) = %v, want ErrHandoffEnded", bad, err)
			}
			if f.m.WaitsForHelp(s.ID, bad) {
				t.Fatalf("WaitsForHelp(epoch=%d) = true, want false", bad)
			}
		}
		if !f.m.WaitsForHelp(s.ID, epoch2) {
			t.Fatal("WaitsForHelp(epoch2) = false")
		}
		if _, err := f.m.TakeControlTurnByLink(s.ID, HandoffHolder("h2"), epoch2); err != nil {
			t.Fatalf("TakeControlTurnByLink(epoch2) = %v", err)
		}
		// Stale EndHandoff(epoch1) still cannot touch epoch2's helper.
		if _, err := f.m.EndHandoff(s.ID, epoch1); !errors.Is(err, ErrHandoffEnded) {
			t.Fatalf("EndHandoff(epoch1) while epoch2 helper active = %v, want ErrHandoffEnded", err)
		}
		if !f.m.ControlledBy(s.ID, HandoffHolder("h2")) {
			t.Fatal("epoch2 helper lost control to stale EndHandoff(epoch1)")
		}
		done, err := f.m.EndHandoff(s.ID, epoch2)
		if err != nil {
			t.Fatal(err)
		}
		if done != nil {
			<-done
		}
	})

	t.Run("stale Probe.Commit is dropped after interruption and HandBack timeout keeps releasing in background", func(t *testing.T) {
		f := newFixture(t)
		fenceEntered := make(chan struct{})
		fenceUnblock := make(chan struct{})
		markFenceEntered := sync.OnceFunc(func() { close(fenceEntered) })
		unblockFence := sync.OnceFunc(func() { close(fenceUnblock) })
		t.Cleanup(unblockFence)

		mux := http.NewServeMux()
		mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
		mux.HandleFunc("POST /input/release", func(w http.ResponseWriter, r *http.Request) {
			markFenceEntered()
			select {
			case <-fenceUnblock:
			case <-r.Context().Done():
				return
			}
			sessionstest.AnswerLift(w, r)
		})
		mux.HandleFunc("DELETE /input/clipboard", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		})
		f.rt.Control = mux

		s := f.start(f.m)
		pr, err := f.m.ProbeLease(context.Background(), s.ID)
		if err != nil {
			t.Fatal(err)
		}
		type pauseRes struct {
			resume func()
			err    error
		}
		paused := make(chan pauseRes, 1)
		go func() {
			r, err := f.m.PauseRecording(s.ID)
			paused <- pauseRes{r, err}
		}()
		<-pr.Ctx.Done()
		committed := false
		if pr.Commit(func() { committed = true }) {
			t.Fatal("stale Probe.Commit succeeded after PauseRecording cancellation")
		}
		if committed {
			t.Fatal("stale Probe.Commit callback ran after PauseRecording cancellation")
		}
		pr.Release()
		gotPause := <-paused
		if gotPause.err != nil {
			t.Fatalf("PauseRecording: %v", gotPause.err)
		}
		gotPause.resume()

		// Start a second probe and interrupt it via TakeControl in a goroutine.
		pr2, err := f.m.ProbeLease(context.Background(), s.ID)
		if err != nil {
			t.Fatal(err)
		}
		took := make(chan error, 1)
		go func() {
			took <- f.m.TakeControl(s.ID, AdminHolder)
		}()
		<-pr2.Ctx.Done()
		committed = false
		if pr2.Commit(func() { committed = true }) {
			t.Fatal("stale Probe.Commit succeeded after TakeControl cancellation")
		}
		if committed {
			t.Fatal("stale Probe.Commit callback ran after TakeControl cancellation")
		}
		pr2.Release()
		if err := <-took; err != nil {
			t.Fatalf("TakeControl: %v", err)
		}

		// HandBack with a short caller context returns ErrHandingBack while release continues.
		shortCtx, cancel := context.WithCancel(context.Background())
		hbErr := make(chan error, 1)
		go func() {
			hbErr <- f.m.HandBack(shortCtx, s.ID)
		}()
		<-fenceEntered
		cancel()
		if err := <-hbErr; !errors.Is(err, ErrHandingBack) {
			t.Fatalf("cancelled HandBack = %v, want ErrHandingBack", err)
		}
		// Agents stay blocked until the background release completes.
		if _, _, err := f.m.AgentInput(context.Background(), s.ID, "tok"); !errors.Is(err, ErrHumanDriving) {
			t.Fatalf("AgentInput while background release running = %v, want ErrHumanDriving", err)
		}
		unblockFence()
		eventually(t, "background release to restore agent control", func() bool {
			_, done, err := f.m.AgentInput(context.Background(), s.ID, "tok")
			if err != nil {
				return false
			}
			done()
			return true
		})
	})
}

func TestFailedStopRestartAndCancellationInvariants(t *testing.T) {
	t.Run("failed stop drains deferred clipboard before restoring Running", func(t *testing.T) {
		f := newFixture(t)
		var (
			mu          sync.Mutex
			clipCleared []string
			stateAtClip State
		)
		var sessionID string
		mux := http.NewServeMux()
		mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
		mux.HandleFunc("POST /input/release", sessionstest.AnswerLift)
		mux.HandleFunc("DELETE /input/clipboard", func(w http.ResponseWriter, r *http.Request) {
			snap, _ := f.m.Live("google")
			mu.Lock()
			clipCleared = append(clipCleared, r.Header.Get(FenceHeader))
			stateAtClip = snap.State
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		})
		f.rt.Control = mux

		s := f.start(f.m)
		sessionID = s.ID
		turn, err := f.m.TakeControlTurn(s.ID, AdminHolder)
		if err != nil {
			t.Fatal(err)
		}

		// While Stopping, ReleaseControl completes without emptying clipboard (sets clipboardLeft).
		f.rt.Mu.Lock()
		f.rt.StopErr = errors.New("runtime stop failed")
		f.rt.BeforeStop = func(string) {
			f.m.ReleaseControl(sessionID)
			mu.Lock()
			n := len(clipCleared)
			mu.Unlock()
			if n != 0 {
				t.Errorf("clipboard emptied during Stopping: count=%d, want 0", n)
			}
		}
		f.rt.Mu.Unlock()

		if _, err := f.m.Stop(context.Background(), s.ID); err == nil {
			t.Fatal("expected Stop to fail")
		}
		snap, ok := f.m.Live("google")
		if !ok || snap.State != Running || snap.HumanControl {
			t.Fatalf("after failed stop: live=%v state=%s human=%v", ok, snap.State, snap.HumanControl)
		}
		mu.Lock()
		gotClears := slices.Clone(clipCleared)
		gotState := stateAtClip
		mu.Unlock()
		wantGen := strconv.FormatUint(turn, 10)
		if !slices.Equal(gotClears, []string{wantGen}) {
			t.Fatalf("deferred clipboard clears = %v, want [%s]", gotClears, wantGen)
		}
		if gotState != Stopping {
			t.Fatalf("session state during deferred clipboard clear = %s, want %s", gotState, Stopping)
		}
	})

	t.Run("failed stop ends active sound capture while recording stays resumable", func(t *testing.T) {
		f, _, _, _, _ := captureFixture(t, true)
		rec := newFakeRecorder()
		f.m.SetRecorder(rec, recording.NewStore(filepath.Join(f.dir, "recordings"), slog.New(slog.DiscardHandler)))
		p, err := f.m.Profiles().Get(context.Background(), "google")
		if err != nil {
			t.Fatal(err)
		}
		p.Record = true
		if _, err := f.m.Profiles().Update(context.Background(), p); err != nil {
			t.Fatal(err)
		}

		s := f.start(f.m)
		ctx := context.Background()
		if _, err := f.m.StartCapture(ctx, s.ID, "tok-a", "agent-a", 10, nil); err != nil {
			t.Fatal(err)
		}
		_, doneIn, err := f.m.AgentInput(ctx, s.ID, "tok-a")
		if err != nil {
			t.Fatal(err)
		}
		wantRecording(t, rec, s.ID, true, "")
		doneIn()

		f.rt.Mu.Lock()
		f.rt.StopErr = errors.New("stop failed")
		f.rt.Mu.Unlock()
		if _, err := f.m.Stop(ctx, s.ID); err == nil {
			t.Fatal("expected Stop to fail")
		}

		// Capture ended permanently on entering Stopping (EndSession -> session_ended).
		eventually(t, "capture to finalize after failed stop", func() bool {
			active, _, _ := f.m.CaptureState(s.ID)
			return !active
		})
		// Session is back Running and a new capture can start.
		if snap, ok := f.m.Live("google"); !ok || snap.State != Running {
			t.Fatalf("after failed stop: live=%v state=%s", ok, snap.State)
		}
		if _, err := f.m.StartCapture(ctx, s.ID, "tok-a", "agent-a", 10, nil); err != nil {
			t.Fatalf("new StartCapture after failed stop = %v", err)
		}
		// Recording remained resumable and opens again on agent action.
		if ls, err := f.m.PageLease(ctx, s.ID, "tok-a"); err != nil {
			t.Fatalf("PageLease after failed stop = %v", err)
		} else {
			wantRecording(t, rec, s.ID, true, "")
			ls.Release()
		}
	})

	t.Run("failed stop during NeedsHelp respects EndHandoff and restores Running", func(t *testing.T) {
		f := newFixture(t)
		s := f.start(f.m)
		epoch, err := f.m.OpenHelp(s.ID)
		if err != nil {
			t.Fatal(err)
		}

		f.rt.Mu.Lock()
		f.rt.StopErr = errors.New("stop failed")
		f.rt.BeforeStop = func(string) {
			if !f.m.WaitsForHelp(s.ID, epoch) {
				t.Errorf("WaitsForHelp = false while Stopping from NeedsHelp")
			}
			if done, err := f.m.EndHandoff(s.ID, epoch); err != nil || done != nil {
				t.Errorf("EndHandoff during Stopping = (%v, %v)", done, err)
			}
			if f.m.WaitsForHelp(s.ID, epoch) {
				t.Errorf("WaitsForHelp = true after EndHandoff during Stopping")
			}
		}
		f.rt.Mu.Unlock()

		if _, err := f.m.Stop(context.Background(), s.ID); err == nil {
			t.Fatal("expected Stop to fail")
		}
		snap, ok := f.m.Live("google")
		if !ok || snap.State != Running {
			t.Fatalf("after failed stop + EndHandoff: live=%v state=%s, want Running", ok, snap.State)
		}
		if ls, err := f.m.PageLease(context.Background(), s.ID, "tok"); err != nil {
			t.Fatalf("agent PageLease after failed stop + EndHandoff = %v", err)
		} else {
			ls.Release()
		}
	})

	t.Run("reconcile stops HadFills sessions, heals resolved NeedsHelp, fences takeoverGen, and fails lost containers", func(t *testing.T) {
		// Subcase A: HadFills session is stopped on Reconcile.
		t.Run("HadFills stopped", func(t *testing.T) {
			f := newFixture(t)
			s := f.start(f.m)
			if err := f.m.RegisterSecret(s.ID, "super-secret-value"); err != nil {
				t.Fatal(err)
			}
			f.m.Close()

			m2 := f.manager()
			if err := m2.Reconcile(context.Background()); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			if _, ok := m2.Live("google"); ok {
				t.Fatal("HadFills session remained live after Reconcile")
			}
			got, err := m2.Get(context.Background(), s.ID)
			if err != nil || got.State != Stopped {
				t.Fatalf("HadFills session after Reconcile = %+v, %v; want Stopped", got, err)
			}
		})

		// Subcase B: takeoverGen fenced and incremented, and NeedsHelp without pending handoff returns to Running.
		t.Run("fences takeoverGen and clears resolved NeedsHelp", func(t *testing.T) {
			f := newFixture(t)
			var (
				mu     sync.Mutex
				fences []string
			)
			mux := http.NewServeMux()
			mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
			mux.HandleFunc("POST /input/release", func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				fences = append(fences, r.Header.Get(FenceHeader))
				mu.Unlock()
				sessionstest.AnswerLift(w, r)
			})
			mux.HandleFunc("DELETE /input/clipboard", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNoContent)
			})
			f.rt.Control = mux

			s := f.start(f.m)
			turn1, err := f.m.TakeControlTurn(s.ID, AdminHolder)
			if err != nil {
				t.Fatal(err)
			}
			f.m.ReleaseControl(s.ID)
			if _, err := f.m.OpenHelp(s.ID); err != nil {
				t.Fatal(err)
			}
			// No row in handoffs table (simulates restart after handoff row resolved).
			f.m.Close()

			mu.Lock()
			fences = nil
			mu.Unlock()

			m2 := f.manager()
			if err := m2.Reconcile(context.Background()); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			snap, ok := m2.Live("google")
			if !ok || snap.State != Running {
				t.Fatalf("reconciled session = %+v, live=%v; want Running", snap, ok)
			}
			mu.Lock()
			gotFences := slices.Clone(fences)
			mu.Unlock()
			wantFence := strconv.FormatUint(turn1, 10)
			if !slices.Equal(gotFences, []string{wantFence}) {
				t.Fatalf("Reconcile fences = %v, want [%s]", gotFences, wantFence)
			}
			turn2, err := m2.TakeControlTurn(s.ID, AdminHolder)
			if err != nil {
				t.Fatal(err)
			}
			if turn2 <= turn1 {
				t.Fatalf("post-reconcile turn2=%d <= pre-restart turn1=%d", turn2, turn1)
			}
			m2.ReleaseControl(s.ID)
		})

		// Subcase C: missing container transitions to Failed on Reconcile.
		t.Run("missing container fails", func(t *testing.T) {
			f := newFixture(t)
			s := f.start(f.m)
			f.m.Close()

			f.rt.Mu.Lock()
			delete(f.rt.Containers, s.ContainerID)
			f.rt.Mu.Unlock()

			m2 := f.manager()
			if err := m2.Reconcile(context.Background()); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			got, err := m2.Get(context.Background(), s.ID)
			if err != nil || got.State != Failed {
				t.Fatalf("lost container session = %+v, %v; want Failed", got, err)
			}
		})

		// Subcase D: container stuck in Docker "created" state is aborted as Failed on Reconcile.
		t.Run("created container aborted", func(t *testing.T) {
			f := newFixture(t)
			s := f.start(f.m)
			f.m.Close()

			f.rt.Mu.Lock()
			f.rt.Containers[s.ContainerID].State = "created"
			f.rt.Mu.Unlock()

			m2 := f.manager()
			if err := m2.Reconcile(context.Background()); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			got, err := m2.Get(context.Background(), s.ID)
			if err != nil || got.State != Failed {
				t.Fatalf("created container session = %+v, %v; want Failed", got, err)
			}
		})
	})

	t.Run("failed stop preserves active human control with refreshed takeCtx", func(t *testing.T) {
		f := newFixture(t)
		s := f.start(f.m)
		turn, err := f.m.TakeControlTurn(s.ID, AdminHolder)
		if err != nil {
			t.Fatal(err)
		}
		takeCtx1, done1, err := f.m.HumanInputTurn(s.ID, AdminHolder, turn)
		if err != nil {
			t.Fatal(err)
		}
		defer done1()

		f.rt.Mu.Lock()
		f.rt.StopErr = errors.New("stop failed")
		f.rt.BeforeStop = func(string) {
			if takeCtx1.Err() == nil {
				t.Errorf("takeCtx1 not cancelled when stop entered Stopping")
			}
			if _, _, err := f.m.HumanInputTurn(s.ID, AdminHolder, turn); !errors.Is(err, ErrNotRunning) {
				t.Errorf("HumanInputTurn while Stopping = %v, want ErrNotRunning", err)
			}
			if f.m.HoldsTurn(s.ID, turn) {
				t.Errorf("HoldsTurn while Stopping = true, want false")
			}
		}
		f.rt.Mu.Unlock()

		if _, err := f.m.Stop(context.Background(), s.ID); err == nil {
			t.Fatal("expected Stop to fail")
		}
		done1()

		if !f.m.HoldsTurn(s.ID, turn) {
			t.Fatal("HoldsTurn after failed stop = false, want true")
		}
		takeCtx2, done2, err := f.m.HumanInputTurn(s.ID, AdminHolder, turn)
		if err != nil {
			t.Fatalf("HumanInputTurn after failed stop = %v", err)
		}
		if takeCtx2.Err() != nil {
			t.Fatalf("refreshed takeCtx2 already cancelled: %v", takeCtx2.Err())
		}
		done2()
		if _, _, err := f.m.AgentInput(context.Background(), s.ID, "tok"); !errors.Is(err, ErrHumanDriving) {
			t.Fatalf("AgentInput while human kept control after failed stop = %v, want ErrHumanDriving", err)
		}
		f.m.ReleaseControl(s.ID)
	})

	t.Run("StopAll drains and refuses new starts while queued PageLease cancellation cleans up", func(t *testing.T) {
		f := newFixture(t)
		s := f.start(f.m)
		ctx := context.Background()

		// Hold the single page turn, queue a second PageLease, and cancel its caller context.
		first, err := f.m.PageLease(ctx, s.ID, "tok-1")
		if err != nil {
			t.Fatal(err)
		}
		waitCtx, cancelWait := context.WithCancel(ctx)
		queuedErr := make(chan error, 1)
		go func() {
			_, err := f.m.PageLease(waitCtx, s.ID, "tok-2")
			queuedErr <- err
		}()
		eventually(t, "tok-2 to appear in ConnectedTokens while queued", func() bool {
			return slices.Contains(f.m.ConnectedTokens(), "tok-2")
		})
		cancelWait()
		if err := <-queuedErr; !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled queued PageLease = %v, want context.Canceled", err)
		}
		if slices.Contains(f.m.ConnectedTokens(), "tok-2") {
			t.Fatal("cancelled queued PageLease remained in ConnectedTokens")
		}
		first.Release()

		// StopAll stops live sessions and refuses subsequent Start with ErrClosed.
		if err := f.m.StopAll(ctx); err != nil {
			t.Fatalf("StopAll: %v", err)
		}
		if _, _, err := f.m.Start(ctx, "google", ""); !errors.Is(err, ErrClosed) {
			t.Fatalf("Start after StopAll = %v, want ErrClosed", err)
		}
	})
}
