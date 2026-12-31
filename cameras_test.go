package oikoarlo

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	arlo "github.com/llehouerou/go-arlo"
	"github.com/llehouerou/oiko/bridge"
	"github.com/llehouerou/oiko/bridge/bridgetest"
)

// fakeClient answers the Bridge's calls from memory, and hands Run's handler
// the events run's emit sends.
type fakeClient struct {
	images  map[string]arlo.LastImages
	stream  string
	library func(from, to time.Time) []arlo.Recording
	s3      network // where the presigned URLs point
	sirens  chan sirenCall
	events  chan arlo.Event
	handled chan struct{}
}

func (f fakeClient) Library(_ context.Context, from, to time.Time) ([]arlo.Recording, error) {
	return f.library(from, to), nil
}

func (f fakeClient) Run(ctx context.Context, handle func(arlo.Event)) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case e := <-f.events:
			handle(e)
			f.handled <- struct{}{}
		}
	}
}

func (fakeClient) SetMode(context.Context, arlo.Mode) error { return nil }

func (f fakeClient) LastImages(_ context.Context, id string) (arlo.LastImages, error) {
	li, ok := f.images[id]
	if !ok {
		return li, errors.New("no camera " + id)
	}
	return li, nil
}

func (f fakeClient) Stream(_ context.Context, id string) (string, error) {
	if _, ok := f.images[id]; !ok {
		return "", errors.New("no camera " + id)
	}
	return f.stream, nil
}

func (f fakeClient) Snapshot(_ context.Context, id string) error {
	if _, ok := f.images[id]; !ok {
		return errors.New("no camera " + id)
	}
	return nil
}

// network is S3 in memory, an http.RoundTripper: each host's handler answers
// its requests, with no socket, so synctest.Wait sees the Bridge idle. Any
// other host is unreachable.
type network map[string]http.Handler

func (n network) RoundTrip(r *http.Request) (*http.Response, error) {
	h, ok := n[r.URL.Host]
	if !ok {
		return nil, errors.New("connection refused")
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Result(), nil
}

const secret = "X-Amz-Signature=s3cr3t"

// cameras is a home with the Bridge online, its base BASE and camera CAM1,
// whose pictures are images, served by s3.
func cameras(t *testing.T, s3 network, images arlo.LastImages) *bridgetest.Home {
	h, _ := home(t, fakeClient{s3: s3, images: map[string]arlo.LastImages{"CAM1": images}})
	return h
}

// home is a home with the Bridge on c online, its base BASE and cameras
// CAM1 and CAM2.
func home(t *testing.T, c fakeClient) (*bridgetest.Home, func(...arlo.Event)) {
	h, emit := run(t, c)
	emit(arlo.Devices{
		{ID: "BASE", Name: "House", Model: "VMB4000", Type: "basestation"},
		{ID: "CAM1", Name: "Gate", Model: "VMC4030P", Type: "camera", BaseID: "BASE"},
		{ID: "CAM2", Name: "Veranda", Model: "VMC4030P", Type: "camera", BaseID: "BASE"},
	}, arlo.Connection{Up: true})
	return h, emit
}

// run runs a Bridge on c as Oiko does, until the test ends: inside
// synctest.Test, which waits for it. emit hands it events as go-arlo does,
// each one handled once emit returns.
func run(t *testing.T, c fakeClient) (h *bridgetest.Home, emit func(...arlo.Event)) {
	c.events, c.handled = make(chan arlo.Event), make(chan struct{})
	b := newBridge(c, slog.New(slog.DiscardHandler))
	b.s3.Transport = c.s3
	h = bridgetest.New(b)
	go b.Run(t.Context(), h.Port())
	return h, func(es ...arlo.Event) {
		for _, e := range es {
			c.events <- e
			<-c.handled
		}
	}
}

// TestPicture serves an older thumbnail and a newer snapshot, and checks the
// more recent wins, the other stands in for a missing one, and no error
// quotes a presigned URL.
func TestPicture(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		older := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
		newer := older.Add(time.Hour)
		s3 := network{"s3.test": http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/image.jpg":
				w.Header().Set("Last-Modified", older.Format(http.TimeFormat))
				w.Write([]byte("image"))
			case "/snapshot.jpg":
				w.Header().Set("Last-Modified", newer.Format(http.TimeFormat))
				w.Write([]byte("snapshot"))
			default:
				http.NotFound(w, r)
			}
		})}
		const u = "http://s3.test"
		image, snapshot, gone := u+"/image.jpg?"+secret, u+"/snapshot.jpg?"+secret, u+"/gone.jpg?"+secret

		for _, c := range []struct {
			name   string
			images arlo.LastImages
			want   string
			taken  time.Time
		}{
			{"snapshot newer", arlo.LastImages{Image: image, Snapshot: snapshot}, "snapshot", newer},
			{"image newer", arlo.LastImages{Image: snapshot, Snapshot: image}, "snapshot", newer},
			{"no snapshot", arlo.LastImages{Image: image}, "image", older},
			{"snapshot gone", arlo.LastImages{Image: image, Snapshot: gone}, "image", older},
			{"image gone", arlo.LastImages{Image: gone, Snapshot: snapshot}, "snapshot", newer},
		} {
			pic, err := cameras(t, s3, c.images).Picture("CAM1", "camera")
			if err != nil {
				t.Errorf("%s: %v", c.name, err)
				continue
			}
			if string(pic.Data) != c.want || pic.ContentType != "image/jpeg" || !pic.Taken.Equal(c.taken) {
				t.Errorf("%s: %q %s %s, want %q taken %s", c.name, pic.Data, pic.ContentType, pic.Taken, c.want, c.taken)
			}
		}

		for _, c := range []struct {
			s3     network
			images arlo.LastImages
		}{
			{s3, arlo.LastImages{Image: gone, Snapshot: gone}},
			{nil, arlo.LastImages{Image: image, Snapshot: snapshot}}, // S3 unreachable
		} {
			_, err := cameras(t, c.s3, c.images).Picture("CAM1", "camera")
			if err == nil {
				t.Errorf("%+v: no error", c.images)
			} else if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), ".jpg") {
				t.Errorf("error quotes a URL: %v", err)
			}
		}
	})
}

// TestStream checks the scheme Oiko gets. bridgetest reads no Live view: the
// test calls Stream as Oiko does.
func TestStream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBridge(fakeClient{images: map[string]arlo.LastImages{"CAM1": {}}, stream: "rtsps://192.0.2.1:443/stream?" + secret}, slog.New(slog.DiscardHandler))
		u, err := b.Stream(t.Context(), "CAM1", "camera")
		if want := "rtspx://192.0.2.1:443/stream?" + secret; err != nil || u != want {
			t.Errorf("stream = %q, %v; want %q", u, err, want)
		}
	})
}

// TestTakePictureThroughOiko has Oiko take CAM1's Picture, as a Member
// Program does.
func TestTakePictureThroughOiko(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s3 := network{"s3.test": http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("now")) })}
		h, emit := home(t, fakeClient{s3: s3, images: map[string]arlo.LastImages{"CAM1": {}}})
		type result struct {
			pic bridge.Picture
			err error
		}
		r := make(chan result, 1)
		go func() {
			pic, err := h.TakePicture("CAM1", "camera")
			r <- result{pic, err}
		}()
		synctest.Wait()
		emit(arlo.SnapshotReady{ID: "CAM1", URL: "http://s3.test/CAM1.jpg?" + secret})
		if got := <-r; got.err != nil || string(got.pic.Data) != "now" {
			t.Errorf("took %q, %v; want now", got.pic.Data, got.err)
		}
	})
}

// TestTakePicture checks that another camera's snapshot leaves the camera
// waiting, its own is fetched and dated by its Last-Modified, else on
// arrival, a missing one fails after 15 s and a late one finds no one
// waiting, and no error quotes a presigned URL. It calls TakePicture
// directly, to pass a ctx and see the waits; TestTakePictureThroughOiko goes
// through bridgetest.
func TestTakePicture(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		shot := time.Now().UTC().Add(-2 * time.Second).Truncate(time.Second) // CAM1's, a second's precision
		s3 := network{"s3.test": http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/CAM1.jpg", "/CAM2.jpg":
				if r.URL.Path == "/CAM1.jpg" {
					w.Header().Set("Last-Modified", shot.Format(http.TimeFormat))
				}
				w.Write([]byte(r.URL.Path[1:5]))
			default:
				http.NotFound(w, r)
			}
		})}
		const u = "http://s3.test/"
		c := fakeClient{s3: s3, images: map[string]arlo.LastImages{"CAM1": {}, "CAM2": {}}}
		c.events, c.handled = make(chan arlo.Event), make(chan struct{})
		b := newBridge(c, slog.New(slog.DiscardHandler))
		b.s3.Transport = s3
		go b.Run(t.Context(), bridgetest.New(b).Port())
		emit := func(e arlo.Event) { c.events <- e; <-c.handled }
		type result struct {
			pic bridge.Picture
			err error
		}
		take := func(ctx context.Context, address string) chan result {
			r := make(chan result, 1)
			go func() {
				pic, err := b.TakePicture(ctx, address, "camera")
				r <- result{pic, err}
			}()
			synctest.Wait()
			return r
		}

		r := take(t.Context(), "CAM1")
		time.Sleep(5 * time.Second)
		emit(arlo.SnapshotReady{ID: "CAM2", URL: u + "CAM2.jpg?" + secret})
		synctest.Wait()
		if len(r) > 0 {
			t.Fatalf("took CAM2's snapshot: %+v", <-r)
		}
		emit(arlo.SnapshotReady{ID: "CAM1", URL: u + "CAM1.jpg?" + secret})
		if got := <-r; got.err != nil || string(got.pic.Data) != "CAM1" || got.pic.ContentType != "image/jpeg" || !got.pic.Taken.Equal(shot) {
			t.Errorf("took %q %s %s, %v; want CAM1 taken %s", got.pic.Data, got.pic.ContentType, got.pic.Taken, got.err, shot)
		}

		r = take(t.Context(), "CAM2")
		time.Sleep(5 * time.Second)
		arrived := time.Now()
		emit(arlo.SnapshotReady{ID: "CAM2", URL: u + "CAM2.jpg?" + secret}) // no Last-Modified
		if got := <-r; got.err != nil || string(got.pic.Data) != "CAM2" || !got.pic.Taken.Equal(arrived) {
			t.Errorf("took %q %s, %v; want CAM2 taken %s", got.pic.Data, got.pic.Taken, got.err, arrived)
		}

		start := time.Now()
		if got := <-take(t.Context(), "CAM1"); got.err == nil || time.Since(start) != 15*time.Second {
			t.Errorf("no snapshot: %v after %s, want an error after 15s", got.err, time.Since(start))
		}
		emit(arlo.SnapshotReady{ID: "CAM1", URL: u + "CAM1.jpg?" + secret}) // late
		b.mu.Lock()
		if len(b.waits) != 0 {
			t.Errorf("%d waits left", len(b.waits))
		}
		b.mu.Unlock()

		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		if got := <-take(ctx, "CAM1"); !errors.Is(got.err, context.DeadlineExceeded) {
			t.Errorf("cancelled: %v", got.err)
		}
		if got := <-take(t.Context(), "CAM9"); got.err == nil {
			t.Error("no camera CAM9: no error")
		}

		r = take(t.Context(), "CAM1")
		emit(arlo.SnapshotReady{ID: "CAM1", URL: u + "gone.jpg?" + secret})
		if got := <-r; got.err == nil {
			t.Error("snapshot gone: no error")
		} else if strings.Contains(got.err.Error(), secret) || strings.Contains(got.err.Error(), ".jpg") {
			t.Errorf("error quotes a URL: %v", got.err)
		}
	})
}

// TestNoCameraRefused: Oiko refuses what is no camera Function before the
// Bridge, which never checks it.
func TestNoCameraRefused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := cameras(t, nil, arlo.LastImages{})
		if _, err := h.Picture("BASE", "arming"); !errors.Is(err, bridgetest.ErrRefused) {
			t.Errorf("picture of the base's arming: %v, want refused", err)
		}
		if _, err := h.TakePicture("BASE", "arming"); !errors.Is(err, bridgetest.ErrRefused) {
			t.Errorf("picture taken by the base's arming: %v, want refused", err)
		}
		if _, err := h.Recordings("CAM1", "occupancy", time.Now(), time.Now()); !errors.Is(err, bridgetest.ErrRefused) {
			t.Errorf("recordings of a camera's occupancy: %v, want refused", err)
		}
	})
}
