package events

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"time"

	"slices"

	"github.com/davecgh/go-spew/spew"
	"github.com/go-logfmt/logfmt"
	"github.com/redhat-cne/sdk-go/pkg/event"
	"github.com/redhat-cne/sdk-go/pkg/event/ptp"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/pod"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/cnf/ran/ptp/internal/tsparams"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"
)

const (
	cardinalityNever = iota
	cardinalityOnlyOnce
)

const (
	eventMatching = iota
	eventNotMatching
	eventNotMatchingDataVal
)

var (
	// containsEventRegexp is a regular expression that matches lines in the logs that contain events.
	containsEventRegexp         = regexp.MustCompile(`msg="(received event|event sent|Got CurrentState:)`)
	containsEventNotStateRegexp = regexp.MustCompile(`msg="(received event|event sent)`)
	// extractEventRegexp is a regular expression that extracts the event JSON from the log line. The event JSON
	// will still have superfluous backslashes after being extracted, however.
	extractEventRegexp = regexp.MustCompile(`\{.*\}`)
	// logs pushed by the cloud event proxy to the consumer are logged with the following prefix.
)

var matchDumper = spew.ConfigState{
	Indent:                  "  ",
	DisableMethods:          true,
	DisablePointerMethods:   true,
	DisablePointerAddresses: true,
}

// Matcher ...
type Matcher struct {
	Name               string
	Event              event.Event
	Cardinality        int
	CardinalityCounter int
	ValueExclusivity   bool
}

// MatcherNever ...
func MatcherNever(name string, ev event.Event) Matcher {
	return Matcher{
		Name:               name,
		Event:              ev,
		Cardinality:        cardinalityNever,
		CardinalityCounter: 0,
	}
}

// MatcherOnlyOnce ...
func MatcherOnlyOnce(name string, ev event.Event, valueExclusive bool) Matcher {
	return Matcher{
		Name:               name,
		Event:              ev,
		Cardinality:        cardinalityOnlyOnce,
		CardinalityCounter: 1,
		ValueExclusivity:   valueExclusive,
	}
}

// waitForEventOptions is a struct that holds options for the WaitForEvent function. Options will update this struct and
// the final result is used to configure the WaitForEvent function.
type waitForEventOptions struct {
	container          string
	ignoreCurrentState bool
}

// WaitForEventOption is a function that modifies the waitForEventOptions struct. It is used to set options for the
// WaitForEvent function. The options are applied in the order they are provided.
type WaitForEventOption func(*waitForEventOptions)

// WithContainer is an option for the WaitForEvent function that specifies the container to check for events. If not
// specified, the default container is used.
func WithContainer(container string) WaitForEventOption {
	return func(options *waitForEventOptions) {
		options.container = container
	}
}

// WithoutCurrentState is an option for the WaitForEvent function that specifies whether to ignore messages about the
// current state of events. This allows for checking only events that are received as a subscription.
func WithoutCurrentState(ignoreCurrentState bool) WaitForEventOption {
	return func(options *waitForEventOptions) {
		options.ignoreCurrentState = ignoreCurrentState
	}
}

// WaitForEvent waits up to the specified timeout for an event to be received by the cloud event consumer. It returns an
// error if no event matches the provided filter within the timeout period.
//
// The startTime is the beginning of the time window to check for events and does not count towards the timeout. All
// logs between startTime and the current time plus the timeout are checked for events.
func WaitForEvent(
	eventPod *pod.Builder,
	startTime time.Time,
	timeout time.Duration,
	filter EventFilter,
	options ...WaitForEventOption) error {
	combinedOptions := waitForEventOptions{}
	for _, option := range options {
		option(&combinedOptions)
	}

	return wait.PollUntilContextTimeout(
		context.TODO(), 5*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
			// Each loop we save the previous start time and set the new start time to the current time.
			// Because the new start time is before the logs are fetched, we can guarantee that no logs are
			// missed. The potential duplicates will not affect the result.
			previousStartTime := startTime
			startTime = time.Now()

			logs, err := eventPod.GetLogsWithOptions(&corev1.PodLogOptions{
				SinceTime: &metav1.Time{Time: previousStartTime},
				Container: combinedOptions.container,
			})
			if err != nil {
				klog.V(tsparams.LogLevel).Infof("Failed to get logs starting at %s for pod: %v", previousStartTime, err)

				return false, nil
			}

			klog.V(tsparams.LogLevel).Infof("Logs: %s", string(logs))

			extractedEvents := extractEventsFromLogs(logs, combinedOptions.ignoreCurrentState)

			klog.V(tsparams.LogLevel).Infof("Extracted events: %#v\nFilter: %#v", extractedEvents, filter)

			return slices.ContainsFunc(extractedEvents, filter.Filter), nil
		})
}

// WaitForEvents ...
// Returns a timestamp of the lastest matching event if all cases are matching.
// Returns an error if unable to match the events.
//
//nolint:gocognit,funlen
func WaitForEvents(
	eventPod *pod.Builder,
	sinceTime time.Time,
	timeout time.Duration,
	matchers []Matcher,
) (time.Time, error) {
	var lastMatchedEvTime time.Time

	pollerErr := wait.PollUntilContextTimeout(
		context.TODO(), 5*time.Second, timeout, true,
		func(ctx context.Context) (bool, error) {
			nextStartTime := sinceTime
			sinceTime = time.Now()

			logs, err := eventPod.GetLogsWithOptions(&corev1.PodLogOptions{
				SinceTime: &metav1.Time{Time: nextStartTime},
			})
			if err != nil {
				return false, err
			}

			events := extractReceivedEventsFromEventConsumerLogs(logs)

			klog.V(tsparams.LogLevel).Infof("events from event consumer: %s", matchDumper.Sdump(events))

			for evIdx, event := range events {
				for _, matcher := range matchers {
					isMatching, err := matchingEvent(matcher.Event, event)

					if isMatching == eventNotMatchingDataVal && matcher.ValueExclusivity {
						return false, fmt.Errorf("exclusive data value match: matcher %s, event id %s, %w",
							matcher.Name, event.ID, err)
					}

					if isMatching != eventMatching {
						klog.V(tsparams.LogLevel).Infof("no match: matcher %s, event id %s, reason %v", matcher.Name, event.ID, err)

						continue
					}

					switch matcher.Cardinality {
					case cardinalityNever:
						return false, fmt.Errorf("event matched: matcher %s, event id %s", matcher.Name, event.ID)

					case cardinalityOnlyOnce:
						if matcher.CardinalityCounter == 0 {
							return false, fmt.Errorf("event matched more than once: %s", matcher.Name)
						}

					default:
						return false, fmt.Errorf("unsupported event matcher cardinality: %s, %d",
							matcher.Name, matcher.Cardinality)
					}

					matchers[evIdx].CardinalityCounter--
					lastMatchedEvTime = event.Time.Time

					break
				}
			}

			var unfulInner []Matcher

			for _, matcher := range matchers {
				if matcher.CardinalityCounter > 0 {
					unfulInner = append(unfulInner, matcher)
				}
			}

			if len(unfulInner) != 0 {
				klog.V(tsparams.LogLevel).Infof("event matchers unfulfilled: %s", matchDumper.Sdump(unfulInner))

				return false, nil
			}

			return true, nil
		})

	var unfulOuter []Matcher

	for _, matcher := range matchers {
		if matcher.CardinalityCounter > 0 {
			unfulOuter = append(unfulOuter, matcher)
		}
	}

	if pollerErr != nil {
		switch {
		case errors.Is(pollerErr, context.DeadlineExceeded) && len(unfulOuter) > 0:
			return time.Time{}, fmt.Errorf("wait for events timed out unfulfilled: %s", matchDumper.Sdump(unfulOuter))
		default:
			return time.Time{}, fmt.Errorf("wait for events aborted: %w", pollerErr)
		}
	}

	return lastMatchedEvTime, nil
}

func extractReceivedEventsFromEventConsumerLogs(logs []byte) []event.Event {
	var events []event.Event

	receivedEventBytes := []byte("received event ")

	for line := range bytes.Lines(logs) {
		if !bytes.Contains(line, receivedEventBytes) {
			continue
		}

		logDecoder := logfmt.NewDecoder(bytes.NewReader(line))
		for logDecoder.ScanRecord() {
			for logDecoder.ScanKeyval() {
				if bytes.Equal(logDecoder.Key(), []byte("msg")) {
					msgBytesTrimmed := bytes.TrimSpace(logDecoder.Value())
					eventBytes, ok := bytes.CutPrefix(msgBytesTrimmed, receivedEventBytes)

					if !ok {
						continue
					}

					var event event.Event
					if err := json.Unmarshal(eventBytes, &event); err != nil {
						klog.V(tsparams.LogLevel).Infof("Failed to unmarshal event: %v", err)

						continue
					}

					events = append(events, event)
				}
			}
		}
	}

	slices.SortFunc(events, func(a, b event.Event) int {
		return a.Time.Time.Compare(b.Time.Time)
	})

	return events
}

func matchingEvent(want, got event.Event) (int, error) {
	if want.Type != "" && want.Type != got.Type {
		return eventNotMatching, fmt.Errorf("event type: want %s, got %s", want.Type, got.Type)
	}

	if want.Source != "" && want.Source != got.Source {
		return eventNotMatching, fmt.Errorf("event source: want %s, got %s", want.Source, got.Source)
	}

	if want.Data != nil {
		for _, wantVal := range want.Data.Values {
			isMatching := eventNotMatching

			var errs []error

			for _, gotVal := range got.Data.Values {
				var err error

				isMatching, err = matchingDataValue(wantVal, gotVal)
				if isMatching == eventMatching {
					break
				}

				if err != nil {
					errs = append(errs, err)
				}
			}

			if isMatching != eventMatching && errs != nil {
				return eventNotMatching, fmt.Errorf("event data value: %w", errors.Join(errs...))
			}
		}
	}

	return eventMatching, nil
}

//nolint:gocognit
func matchingDataValue(want, got event.DataValue) (int, error) {
	if want.Resource != "" && want.Resource != got.Resource {
		return eventNotMatching, fmt.Errorf("data value resource: want %s, got %s",
			want.Resource, got.Resource)
	}

	if want.DataType != "" && want.DataType != got.DataType {
		return eventNotMatching, fmt.Errorf("data value data type: want %s, got %s",
			want.DataType, got.DataType)
	}

	if want.Value != nil {
		if want.DataType == "" && want.ValueType == "" {
			return eventNotMatching, fmt.Errorf("missing data type or value type")
		}

		if want.ValueType == "" {
			switch want.DataType {
			case event.METRIC:
				want.ValueType = event.DECIMAL

			case event.NOTIFICATION:
				want.ValueType = event.ENUMERATION

			default:
				return eventNotMatching, fmt.Errorf("unsupported data type: %s", want.DataType)
			}
		}

		//nolint:exhaustive
		switch want.ValueType {
		case event.ENUMERATION:
			wantSyncState, wantOk := want.Value.(ptp.SyncState)

			if !wantOk {
				return eventNotMatching, fmt.Errorf("failed to cast want value to sync state: %s ",
					want.Value)
			}

			gotStr, gotOk := got.Value.(string)
			if !gotOk {
				return eventNotMatching, fmt.Errorf("failed to cast got value to string: %s ",
					want.Value)
			}

			if string(wantSyncState) != gotStr {
				return eventNotMatchingDataVal, fmt.Errorf("enumuration value: want %s, got %s",
					want.Value, got.Value)
			}

		case event.DECIMAL:
			wantFloat, wantOk := want.Value.(float64)

			if !wantOk {
				return eventNotMatching, fmt.Errorf("failed to cast want value to float64: %s ",
					want.Value)
			}

			gotFloat, gotOk := got.Value.(float64)
			if !gotOk {
				return eventNotMatching, fmt.Errorf("failed to cast got value to float64: %s ",
					want.Value)
			}

			if wantFloat != gotFloat {
				return eventNotMatchingDataVal, fmt.Errorf("deicmal value: want %s, got %s",
					want.Value, got.Value)
			}

		default:
			return eventNotMatching, fmt.Errorf("unsupported value type: %s", want.ValueType)
		}
	}

	return eventMatching, nil
}

// extractEventsFromLogs extracts events from the logs of either the cloud event consumer or the cloud event proxy
// containers. Rather than return errors, this function logs them and ignores the line. All lines that were able to be
// parsed into events are returned.
func extractEventsFromLogs(logs []byte, ignoreCurrentState bool) []event.Event {
	var extractedEvents []event.Event

	for line := range bytes.Lines(logs) {
		matcher := containsEventRegexp
		if ignoreCurrentState {
			matcher = containsEventNotStateRegexp
		}

		if !matcher.Match(line) {
			continue
		}

		eventJSON := extractEventRegexp.Find(line)
		if len(eventJSON) == 0 {
			continue
		}

		// The entire log message is formatted as a quoted string, but the extracted JSON does not include the
		// double quotes. They must be added before calling Unquote.
		unquotedEventJSON, err := strconv.Unquote(`"` + string(eventJSON) + `"`)
		if err != nil {
			klog.V(tsparams.LogLevel).Infof("Failed to unquote event JSON: %v", err)

			continue
		}

		// Event provides a custom function for unmarshalling JSON that handles the different field names
		// between API versions.
		var extractedEvent event.Event

		err = json.Unmarshal([]byte(unquotedEventJSON), &extractedEvent)
		if err != nil {
			klog.V(tsparams.LogLevel).Infof("Failed to unmarshal event: %v", err)

			continue
		}

		extractedEvents = append(extractedEvents, extractedEvent)
	}

	return extractedEvents
}
