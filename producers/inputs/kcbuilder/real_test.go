package kcbuilder

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/lythka/hao/core/artifact"
	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/producers/inputs/apple27"
)

func realConfig(t *testing.T) (Config, artifact.RowHandle) {
	t.Helper()
	top := os.Getenv("HAO_KCBUILDER_TOP")
	if top == "" {
		t.Skip("HAO_KCBUILDER_TOP is not set")
	}
	store, err := artifact.OpenPinStore(top, "mbp92-26B131")
	if err != nil {
		t.Fatal(err)
	}
	r, ok := store.Find("tahoe_os_cache_x86_64h")
	if !ok {
		t.Fatal("no row tahoe_os_cache_x86_64h")
	}
	row, _ := store.Find(Row)
	return Config{Top: top, Store: store, Cache: r.Path(), CachePin: apple27.Pin{SHA256: r.SHA256()}, Commit: "test"}, row
}

func runStage(t *testing.T, c Config, row artifact.RowHandle, out string, see func(work.Event, func())) (work.End, error) {
	t.Helper()
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	stop := func() { cancel(work.ErrStopped) }
	id := work.StepID("make:" + Row)
	cap, err := work.RunStepWith(ctx, id, func(e work.Event) {
		if see != nil {
			see(e, stop)
		}
	}, func(ctx context.Context, rep *work.Report) error { return Stage(ctx, rep, c, row, out) })
	return cap.LastEnd, err
}

func TestTheRealRow(t *testing.T) {
	c, row := realConfig(t)
	start := time.Now()
	phase := ""
	end, err := runStage(t, c, row, t.TempDir(), func(e work.Event, _ func()) {
		switch e := e.(type) {
		case work.Progress:
			if e.Phase != phase {
				t.Logf("%6.2f s  %s (%.1f MB)", time.Since(start).Seconds(), e.Phase, float64(e.Total)/1e6)
				phase = e.Phase
			}
			if e.Total > 0 && e.Done > e.Total {
				t.Errorf("%s: %d of %d", e.Phase, e.Done, e.Total)
			}
		case work.Line:
			t.Logf("%6.2f s  %.200s", time.Since(start).Seconds(), e.Text)
		}
	})
	t.Logf("%v in %.2f s", end.State, time.Since(start).Seconds())
	if err != nil || !end.State.OK() {
		var s *work.Stop
		if errors.As(err, &s) {
			err = fmt.Errorf("%w (%v)", err, s.Err)
		}
		t.Fatal(err)
	}
}
