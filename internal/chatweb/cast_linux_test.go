package chatweb

import (
	"bytes"
	"context"
	"image"
	"image/jpeg"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
)

func testJPEG(t *testing.T, shade uint8) []byte {
	t.Helper()
	img := image.NewGray(image.Rect(0, 0, 8, 8))
	for i := range img.Pix {
		img.Pix[i] = shade
	}
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, nil); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// The page's last picture always arrives: one that comes faster than the stream's rate is
// held and sent by the next poll, not dropped (a page that then stands still sends no other).
func TestLastPictureIsSent(t *testing.T) {
	v, now := testView()
	v.hub = sidecar.NewHub(func(ctx context.Context, gen int) { <-ctx.Done() }, v.metaRecord)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := &recBuf{}
	go func() { _ = v.hub.Watch(ctx, w, nil) }()
	waitFor(t, "a viewer", func() bool { return v.hub.Viewers() == 1 })
	v.mu.Lock()
	v.cast.target, v.cast.sid = "T1", "S1"
	v.mu.Unlock()
	r := &castRun{v: v, ctx: ctx, bucket: sidecar.NewBucket(v.now()), fps: castBurst}
	sent := 0
	for i := range 10 {
		r.offerJPEG(testJPEG(t, uint8(20*i)), 8, 8)
		if r.held == nil {
			sent++
		}
	}
	if sent != castBurst || r.held == nil {
		t.Fatalf("%d of 10 pictures at once sent, held %v", sent, r.held != nil)
	}
	last := testJPEG(t, 180)
	*now = now.Add(castTick)
	r.poll()
	if r.held != nil {
		t.Fatal("the last picture is still held a tick later")
	}
	waitFor(t, "the last picture", func() bool { return w.count('F') > 0 && bytes.Equal(w.lastFrame(t), last) })
}
