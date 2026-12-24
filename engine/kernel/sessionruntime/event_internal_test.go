package sessionruntime

import (
	"testing"
	"time"
)

func TestEventCloneWorkAbandonedDetaches(t *testing.T) {
	orig := Event{Kind: EventWorkAbandoned, WorkAbandoned: &WorkAbandonedEvent{
		Work: AbandonedWork{Kind: AbandonedWorkTool, Reason: AbandonShutdownDrain, Elapsed: time.Second}}}
	c := orig.clone()
	if c.WorkAbandoned == nil || c.WorkAbandoned == orig.WorkAbandoned || *c.WorkAbandoned != *orig.WorkAbandoned {
		t.Fatalf("clone = %+v; want an equal, distinct payload", c.WorkAbandoned)
	}
	c.WorkAbandoned.Work.Elapsed = time.Hour
	c.WorkAbandoned.Work.Kind = AbandonedWorkModel
	if orig.WorkAbandoned.Work.Elapsed != time.Second || orig.WorkAbandoned.Work.Kind != AbandonedWorkTool {
		t.Fatalf("mutating the clone changed the original: %+v", orig.WorkAbandoned)
	}
}
