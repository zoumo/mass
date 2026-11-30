package agentrelay

import (
	"context"
	"maps"
	"time"

	"github.com/google/uuid"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

// ReadHistory adapts the ordered SDK history facts on the original load route.
// The sink's backpressure and errors propagate directly to the reader.
func ReadHistory(ctx context.Context, sink Sink, route events.StreamRoute, loadID string, history agent.HistoryReader, keepNativeRaw bool) error {
	_, err := history.Read(ctx, func(ctx context.Context, record agent.HistoryRecord) error {
		meta := make(map[string]any, len(record.Meta)+2)
		maps.Copy(meta, record.Meta)
		meta["native"] = record.Native
		if keepNativeRaw {
			// Preserve the original Claude JSONL alongside decoded evidence.
			meta["nativeRaw"] = string(record.Native)
		}
		normalized, err := normalizeJSON(meta)
		if err != nil {
			return runtime.InvalidArgument("agent history metadata is not valid JSON")
		}
		at := time.Now().UTC()
		if record.Time != nil {
			at = *record.Time
		}
		event, err := events.NewEvent(events.EventBase{
			EventID:     uuid.NewString(),
			Namespace:   route.Namespace,
			SessionName: route.SessionName,
			SessionID:   route.SessionID,
			Time:        at,
			ItemID:      record.ItemID,
			Meta:        normalized.(map[string]any),
			Replay: &events.ReplaySource{
				LoadID:         loadID,
				NativeRecordID: record.NativeRecordID,
				NativeParentID: record.NativeParentID,
			},
		}, record.Payload, route.Source)
		if err != nil {
			return runtime.InvalidArgument(err.Error())
		}
		return sink(ctx, event)
	})
	return err
}
