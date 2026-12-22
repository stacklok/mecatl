package session

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/history/format"
)

func TestInteractionEveryMinimalEndingReservation(t *testing.T) {
	reasons := []RunEndedReason{RunEndedLimit, RunEndedCaptureFailed}
	for _, stage := range []string{"bound", "pending", "calls"} {
		for _, reason := range reasons {
			for _, dimension := range []string{"records", "bytes", "work"} {
				for _, short := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/%s/%s/short=%t", stage, reason, dimension, short), func(t *testing.T) {
						s := interactionFixture(t, stage)
						run := s.Snapshot().ActiveRun()
						contextRecord := interactionRecord(t)(newRootInstructionsRecord(RootInstructions{}, s.policy.PayloadLimits))
						ending := interactionRecord(t)(newRunEndedRecord(RunEnded{Reason: reason, BulkToolCloseout: true}, run, s.policy.PayloadLimits))
						largest := interactionRecord(t)(newRunEndedRecord(RunEnded{Reason: RunEndedCaptureFailed, BulkToolCloseout: true}, run, s.policy.PayloadLimits))
						p := s.policy
						switch dimension {
						case "records":
							p.SoftMaxRetainedRecords = s.state.records + 1
							p.MaxRetainedRecords = s.state.records + 2
							if short {
								p.MaxRetainedRecords--
							}
						case "bytes":
							p.SoftMaxPayloadBytes = s.state.payloadBytes + uint64(len(contextRecord.value.Payload))
							p.MaxPayloadBytes = p.SoftMaxPayloadBytes + uint64(len(largest.value.Payload))
							if short {
								p.MaxPayloadBytes--
							}
						case "work":
							units := uint64(p.PayloadLimits.MaxBytes) + uint64(p.PayloadLimits.MaxNodes) + uint64(p.PayloadLimits.MaxCollectionElements)
							p.SoftMaxDecodedWork = uint64(s.state.records+1) * units
							p.MaxDecodedWork = uint64(s.state.records+2) * units
							if short {
								p.MaxDecodedWork--
							}
						}
						s.policy = p
						before := detachedSessionState(s.state)
						b, err := s.BeginCommit()
						interactionCheck(t, err)
						interactionCheck(t, b.ReplaceRootInstructions(run.sessionID, RootInstructions{}))
						_, err = s.SubmitCommit(context.Background(), b)
						if short {
							if !errors.Is(err, codec.ErrLimitExceeded) || errors.Is(err, ErrAcceptanceUnknown) || !reflect.DeepEqual(before, detachedSessionState(s.state)) {
								t.Fatalf("reservation one short: %v", err)
							}
							return
						}
						interactionCheck(t, err)
						active := s.state.view.lifecycle
						prepared, err := s.prepareEnding(reason)
						interactionCheck(t, err)
						ending.value.Timestamp = math.MinInt64
						if len(prepared.commit.Records) != 1 || !prepared.commit.Records[0].Equal(ending.format()) {
							t.Fatal("reservation not actual minimal ending")
						}
						b, err = s.BeginCommit()
						interactionCheck(t, err)
						interactionCheck(t, b.AddRunEnded(run, RunEnded{Reason: reason, BulkToolCloseout: true}))
						_, err = s.SubmitCommit(context.Background(), b)
						interactionCheck(t, err)
						if s.state.view.lifecycle.pending != active.pending || s.state.view.lifecycle.calls != active.calls || s.state.view.lifecycle.frontier != active.frontier || s.state.view.lifecycle.accounted != active.accounted {
							t.Fatal("ending erased uncertainty")
						}
						loaded, err := Load(context.Background(), s.history, run.sessionID, testConfigFor(p))
						interactionCheck(t, err)
						if !reflect.DeepEqual(s.Snapshot(), loaded.Snapshot()) {
							t.Fatal("hard-only ending replay")
						}
					})
				}
			}
		}
	}
	// Labels have unequal sizes. The actual largest supported minimal ending
	// bounds every reason, including at maximum run widths.
	for _, ordinal := range []uint64{1, 23, 24, 255, 256, math.MaxUint64} {
		s, _ := internalFixture(t)
		run := RunID{sessionID: s.Snapshot().SessionID(), ordinal: ordinal}
		largest := interactionRecord(t)(newRunEndedRecord(RunEnded{Reason: RunEndedCaptureFailed, BulkToolCloseout: true}, run, s.policy.PayloadLimits))
		for _, reason := range reasons {
			r := interactionRecord(t)(newRunEndedRecord(RunEnded{Reason: reason, BulkToolCloseout: true}, run, s.policy.PayloadLimits))
			if len(r.value.Payload) > len(largest.value.Payload) {
				t.Fatalf("%s exceeds reserved minimal shape", reason)
			}
			if reason == RunEndedLimit && len(r.value.Payload) == len(largest.value.Payload) {
				t.Fatal("fixture must exercise unequal label lengths")
			}
		}
	}
}

// TestInteractionOnlyLimitAndCaptureFailedAreMinimalEndings pins that user
// cancellation and host interruption never receive the emergency soft-limit
// bypass or reservation, and that every closed label fits the reserved shape.
func TestInteractionOnlyLimitAndCaptureFailedAreMinimalEndings(t *testing.T) {
	s, _ := internalFixture(t)
	run := RunID{sessionID: s.Snapshot().SessionID(), ordinal: math.MaxUint64}
	largest := interactionRecord(t)(newRunEndedRecord(RunEnded{Reason: RunEndedCaptureFailed, BulkToolCloseout: true}, run, s.policy.PayloadLimits))
	for _, reason := range []RunEndedReason{RunEndedError, RunEndedRefusal, RunEndedCancelled, RunEndedInterrupted, RunEndedLimit, RunEndedCaptureFailed} {
		r := interactionRecord(t)(newRunEndedRecord(RunEnded{Reason: reason, BulkToolCloseout: true}, run, s.policy.PayloadLimits))
		if len(r.value.Payload) > len(largest.value.Payload) {
			t.Fatalf("%s exceeds reserved minimal shape", reason)
		}
		if want := reason == RunEndedLimit || reason == RunEndedCaptureFailed; r.minimalEnding() != want {
			t.Fatalf("%s minimalEnding = %t, want %t", reason, !want, want)
		}
	}
}

func TestInteractionMinimalEndingExactHardBounds(t *testing.T) {
	for _, reason := range []RunEndedReason{RunEndedLimit, RunEndedCaptureFailed} {
		for _, dimension := range []string{"records", "bytes", "work"} {
			for _, short := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/short=%t", reason, dimension, short), func(t *testing.T) {
					s := interactionFixture(t, "bound")
					r := interactionRecord(t)(newRunEndedRecord(RunEnded{Reason: reason, BulkToolCloseout: true}, s.Snapshot().ActiveRun(), s.policy.PayloadLimits))
					run := s.Snapshot().ActiveRun()
					switch dimension {
					case "records":
						s.policy.SoftMaxRetainedRecords = s.state.records
						s.policy.MaxRetainedRecords = s.state.records + 1
						if short {
							s.policy.MaxRetainedRecords--
						}
					case "bytes":
						s.policy.SoftMaxPayloadBytes = s.state.payloadBytes
						s.policy.MaxPayloadBytes = s.state.payloadBytes + uint64(len(r.value.Payload))
						if short {
							s.policy.MaxPayloadBytes--
						}
					case "work":
						l := s.policy.PayloadLimits
						units := uint64(l.MaxBytes) + uint64(l.MaxNodes) + uint64(l.MaxCollectionElements)
						s.policy.SoftMaxDecodedWork = uint64(s.state.records) * units
						s.policy.MaxDecodedWork = uint64(s.state.records+1) * units
						if short {
							s.policy.MaxDecodedWork--
						}
					}
					before := detachedSessionState(s.state)
					b, err := s.BeginCommit()
					interactionCheck(t, err)
					interactionCheck(t, b.AddRunEnded(run, RunEnded{Reason: reason, BulkToolCloseout: true}))
					_, err = s.SubmitCommit(context.Background(), b)
					if short {
						if !errors.Is(err, codec.ErrLimitExceeded) || errors.Is(err, ErrAcceptanceUnknown) || !reflect.DeepEqual(before, detachedSessionState(s.state)) {
							t.Fatalf("one-short minimal ending: %v", err)
						}
						return
					}
					interactionCheck(t, err)
					interactionReplay(t, s)
				})
			}
		}
	}
}

func TestInteractionMinimalEndingEncodingPolicyDimensions(t *testing.T) {
	for _, reason := range []RunEndedReason{RunEndedLimit, RunEndedCaptureFailed} {
		for _, owner := range []string{"payload", "session envelope", "history envelope"} {
			for field := range reflect.TypeFor[codec.Limits]().NumField() {
				name := reflect.TypeFor[codec.Limits]().Field(field).Name
				t.Run(fmt.Sprintf("%s/%s/%s", reason, owner, name), func(t *testing.T) {
					s := interactionFixture(t, "bound")
					// Synthetic identity/envelope maxima avoid impossible-length chains.
					s.state.view.lifecycle.activeRun.ordinal = math.MaxUint64
					s.state.view.lifecycle.runs = math.MaxUint64
					s.state.view.head.Sequence = math.MaxInt64 - 1
					ending, err := s.prepareEnding(reason)
					interactionCheck(t, err)
					var value codec.Marshaler = ending.commit
					limits := s.policy.CommitLimits
					if owner == "payload" {
						value = RunEnded{RunID: s.Snapshot().ActiveRun().SessionRelative(), Reason: reason, BulkToolCloseout: true}
						limits = s.policy.PayloadLimits
					}
					lo, hi := 1, int(reflect.ValueOf(limits).Field(field).Int())
					for lo < hi {
						mid := lo + (hi-lo)/2
						l := limits
						reflect.ValueOf(&l).Elem().Field(field).SetInt(int64(mid))
						if _, err := codec.Encode(value, l); err == nil {
							hi = mid
						} else {
							lo = mid + 1
						}
					}
					for _, short := range []bool{false, true} {
						// An unused dimension may already fit its smallest valid policy;
						// zero is invalid policy, not a one-short encoding boundary.
						if short && lo == 1 {
							continue
						}
						l := limits
						n := lo
						if short {
							n--
						}
						reflect.ValueOf(&l).Elem().Field(field).SetInt(int64(n))
						want := codec.ErrLimitExceeded
						switch owner {
						case "payload":
							s.policy.PayloadLimits = l
						case "session envelope":
							s.policy.CommitLimits = l
						case "history envelope":
							// Identify must reject without calling this backend.
							backend := &closeoutEnvelopeBackend{}
							s.history, err = history.New(backend, history.Policy{CommitLimits: l, RetryWindow: 16, MaxPageBytes: l.MaxBytes, MaxPageCommits: 2})
							interactionCheck(t, err)
							want = history.ErrInvalid
						}
						got, err := s.prepareEnding(reason)
						if reason == RunEndedCaptureFailed {
							reserveErr := s.reserveEnding(s.Snapshot().Head(), s.state.view.lifecycle, s.state.records, s.state.payloadBytes)
							if (short && !errors.Is(reserveErr, want)) || (!short && reserveErr != nil) {
								t.Fatalf("maximum-shape reservation: %v", reserveErr)
							}
						}
						if short {
							if !errors.Is(err, want) || !reflect.DeepEqual(got, prepared{}) {
								t.Fatalf("one-short %s: %v", owner, err)
							}
						} else if err != nil || got.ref != ending.ref || !got.commit.Equal(ending.commit) {
							t.Fatalf("exact %s changed ending: %v", owner, err)
						}
					}
				})
			}
		}
	}
}

func TestInteractionDetailedAndMixedEndingsStaySoftBounded(t *testing.T) {
	for _, mode := range []string{"detail", "empty detail", "capture", "mixed"} {
		t.Run(mode, func(t *testing.T) {
			s := interactionFixture(t, "pending")
			run := s.Snapshot().ActiveRun()
			before := detachedSessionState(s.state)
			s.policy.SoftMaxRetainedRecords = s.state.records
			b, err := s.BeginCommit()
			interactionCheck(t, err)
			ending := RunEnded{Reason: RunEndedCaptureFailed, BulkToolCloseout: true}
			switch mode {
			case "detail":
				ending.Explanation = new("safe explanation")
			case "empty detail":
				ending.Explanation = new("")
			case "capture":
				ending.Capture = &CaptureFailureEvidence{RequestID: s.state.view.lifecycle.pending.RunRelative()}
			case "mixed":
				interactionCheck(t, b.ReplaceRootInstructions(run.sessionID, RootInstructions{}))
			}
			interactionCheck(t, b.AddRunEnded(run, ending))
			_, err = s.SubmitCommit(context.Background(), b)
			if !errors.Is(err, codec.ErrLimitExceeded) || errors.Is(err, ErrAcceptanceUnknown) || !reflect.DeepEqual(before, detachedSessionState(s.state)) {
				t.Fatalf("soft bypass: %v", err)
			}
			interactionSubmit(t, s, func(b *SessionCommit) {
				interactionCheck(t, b.AddRunEnded(s.Snapshot().ActiveRun(), RunEnded{Reason: RunEndedCaptureFailed, BulkToolCloseout: true}))
			})
		})
	}
}

func TestInteractionHistoryPolicyReservesExactNextEndingWithoutIO(t *testing.T) {
	for _, short := range []bool{false, true} {
		t.Run(fmt.Sprint(short), func(t *testing.T) {
			s, backend := closeoutWidthPrefix(t)
			run := RunID{sessionID: s.Snapshot().SessionID(), ordinal: uint64(s.Snapshot().RunCount()) + 1}
			start := interactionRecord(t)(newRunStartedRecord(RunStarted{ID: run.SessionRelative()}, s.policy.PayloadLimits))
			candidate, err := s.prepare([]*materializedRecord{start}, 0, 1)
			interactionCheck(t, err)
			ending := interactionRecord(t)(newRunEndedRecord(RunEnded{Reason: RunEndedCaptureFailed, BulkToolCloseout: true}, run, s.policy.PayloadLimits))
			ending.value.Timestamp = math.MinInt64
			next := format.Commit{FormatVersion: 1, Timestamp: math.MinInt64, InstanceID: math.MaxUint64, Sequence: 24, Parent: new(candidate.ref.CID), Records: []format.Record{ending.format()}}
			budget, err := codec.NewBudget(s.policy.CommitLimits)
			interactionCheck(t, err)
			interactionCheck(t, next.CheckCBOR(&budget, 0, math.MaxInt))
			limits := s.policy.CommitLimits
			limits.MaxBytes = budget.EstimatedBytes()
			if short {
				limits.MaxBytes--
			}
			limits.MaxStringBytes = min(limits.MaxStringBytes, limits.MaxBytes)
			limits.MaxByteStringBytes = min(limits.MaxByteStringBytes, limits.MaxBytes)
			s.history, err = history.New(backend, history.Policy{CommitLimits: limits, RetryWindow: 16, MaxPageBytes: limits.MaxBytes, MaxPageCommits: 2})
			interactionCheck(t, err)
			if _, err := s.history.Identify(run.sessionID.ResourceID(), candidate.commit); err != nil {
				t.Fatalf("candidate itself must fit tighter history: %v", err)
			}
			attempts := backend.appends
			_, err = s.prepare([]*materializedRecord{start}, 0, 1)
			if backend.appends != attempts {
				t.Fatal("Identify reservation did I/O")
			}
			if short {
				if !errors.Is(err, history.ErrInvalid) {
					t.Fatalf("missing tighter History reservation: %v", err)
				}
				return
			}
			interactionCheck(t, err)
			interactionSubmit(t, s, func(b *SessionCommit) {
				got, e := b.StartRun()
				interactionCheck(t, e)
				if got != run {
					t.Fatal("run")
				}
			})
			s.config = Config{Policy: s.policy, InstanceID: math.MaxUint64, Now: func() time.Time { return time.Unix(0, math.MinInt64) }}
			interactionSubmit(t, s, func(b *SessionCommit) {
				interactionCheck(t, b.AddRunEnded(s.Snapshot().ActiveRun(), RunEnded{Reason: RunEndedCaptureFailed, BulkToolCloseout: true}))
			})
		})
	}
}

func TestInteractionCaptureEvidenceMembershipAndPreservation(t *testing.T) {
	for _, wrong := range []bool{false, true} {
		t.Run(fmt.Sprint(wrong), func(t *testing.T) {
			s := interactionFixture(t, "pending")
			pending := s.state.view.lifecycle.pending
			capture := CaptureFailureEvidence{RequestID: pending.RunRelative(), Evidence: &ObservedEvidence{Correlation: new("safe")}}
			report := UsageReport{State: UsageReportActive, Buckets: []UsageBucket{{SelectedModel: new("model"), Counters: UsageCounters{Input: new(int64(0))}}, {SelectedRoute: new("route")}}}
			if wrong {
				capture.RequestID++
			}
			ending := RunEnded{Reason: RunEndedCaptureFailed, Capture: &capture}
			r := interactionRecord(t)(newRunEndedRecord(ending, pending.runID, s.policy.PayloadLimits))
			c := interactionCommit(t, s, []*materializedRecord{r})
			before := detachedSessionState(s.state)
			b, err := s.BeginCommit()
			interactionCheck(t, err)
			err = b.AddRunEnded(pending.runID, ending)
			if wrong {
				if !errors.Is(err, ErrTransition) {
					t.Fatal("foreign pending capture admitted")
				}
				interactionCheck(t, b.Discard())
				if err = s.apply(c); !errors.Is(err, ErrTransition) || !reflect.DeepEqual(before, detachedSessionState(s.state)) {
					t.Fatalf("decoded capture membership: %v", err)
				}
				return
			}
			interactionCheck(t, err)
			_, err = b.AddUsage(nil, &pending, UsagePurposeMain, report)
			interactionCheck(t, err)
			*report.Buckets[0].Counters.Input = 7
			*report.Buckets[0].SelectedModel = "mutated"
			report.Buckets[1] = UsageBucket{}
			_, err = s.SubmitCommit(context.Background(), b)
			interactionCheck(t, err)
			v, ok := s.Snapshot().RecordAt(s.Snapshot().RecordCount() - 2).RunEnded()
			if !ok {
				t.Fatal("ending")
			}
			captureView, present := v.Capture()
			if !present || captureView.RequestID() != pending {
				t.Fatal("capture evidence missing")
			}
			usageRecord, usagePresent := s.Snapshot().RecordAt(s.Snapshot().RecordCount() - 1).Usage()
			buckets := usageRecord.Report().Buckets()
			input, inputPresent := buckets.At(0).Counters().Input()
			model, modelPresent := buckets.At(0).SelectedModel()
			route, routePresent := buckets.At(1).SelectedRoute()
			if !usagePresent || buckets.Len() != 2 || !inputPresent || input != 0 || !modelPresent || model != "model" || !routePresent || route != "route" {
				t.Fatal("capture evidence lost/aliased")
			}
			exported := usageRecord.Report().MutableClone()
			*exported.Buckets[0].Counters.Input = 1
			exported.Buckets[1] = UsageBucket{}
			againUsage, _ := s.Snapshot().RecordAt(s.Snapshot().RecordCount() - 1).Usage()
			againInput, _ := againUsage.Report().Buckets().At(0).Counters().Input()
			againRoute, _ := againUsage.Report().Buckets().At(1).SelectedRoute()
			if againInput != 0 || againRoute != "route" || s.state.view.lifecycle.pending != pending {
				t.Fatal("capture export mutated fact or resolved request")
			}
			loaded, err := Load(context.Background(), s.history, pending.runID.sessionID, testConfigFor(s.policy))
			interactionCheck(t, err)
			if !reflect.DeepEqual(s.Snapshot(), loaded.Snapshot()) {
				t.Fatal("capture replay")
			}
		})
	}
}
