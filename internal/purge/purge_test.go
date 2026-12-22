package purge

import (
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func TestParseAndMatch(t *testing.T) {
	cases := []struct {
		in      string
		yes, no []string
	}{
		{"/news", []string{"/news"}, []string{"/news/1", "/"}},
		{"/img/*", []string{"/img/", "/img/a/b.png"}, []string{"/img", "/other"}},
		{"/caf%C3%A9", []string{"/café"}, []string{"/caf%C3%A9"}},
		{"*", []string{"/", "/x"}, nil},
	}
	for _, c := range cases {
		p, err := Parse(c.in)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range c.yes {
			if !p.Matches(s) {
				t.Errorf("%s should match %s", c.in, s)
			}
		}
		for _, s := range c.no {
			if p.Matches(s) {
				t.Errorf("%s should not match %s", c.in, s)
			}
		}
	}
	for _, bad := range []string{"", "news", "/a?b=1", "/%zz"} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("Parse(%q) succeeded", bad)
		}
	}
	if !(Purge{Kind: "from-the-future"}).Matches("/x") {
		t.Error("an unknown kind must purge everything")
	}
}

// subscribe starts a subscriber and waits until it is in place.
func subscribe(t *testing.T, addr string) (*redis.Client, chan Purge) {
	rdb := redis.NewClient(&redis.Options{Addr: addr})
	t.Cleanup(func() { rdb.Close() })
	got := make(chan Purge, 100)
	go Subscribe(t.Context(), rdb, slog.New(slog.DiscardHandler), func(p Purge) { got <- p })
	expect(t, got, Purge{Kind: All})
	return rdb, got
}

func expect(t *testing.T, got chan Purge, want Purge) {
	t.Helper()
	select {
	case p := <-got:
		if p != want {
			t.Fatalf("got %+v, want %+v", p, want)
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("timed out waiting for %+v", want)
	}
}

func TestEverySubscriberGetsEveryPurge(t *testing.T) {
	addr := os.Getenv("MINICDN_TEST_REDIS") // a real server, if one is given
	if addr == "" {
		addr = miniredis.RunT(t).Addr()
	}
	rdb, a := subscribe(t, addr)
	_, b := subscribe(t, addr)
	for _, p := range []Purge{{URL, "/x"}, {Prefix, "/img/"}} {
		if err := Publish(t.Context(), rdb, p); err != nil {
			t.Fatal(err)
		}
		expect(t, a, p)
		expect(t, b, p)
	}
}

func TestCatchesUpAfterDisconnect(t *testing.T) {
	t.Parallel()
	m := miniredis.RunT(t)
	_, got := subscribe(t, m.Addr())

	m.SetError("LOADING simulated outage")
	time.Sleep(3 * time.Second) // longer than a blocking read
	m.SetError("")
	other := redis.NewClient(&redis.Options{Addr: m.Addr()})
	defer other.Close()
	p := Purge{URL, "/missed"}
	if err := Publish(t.Context(), other, p); err != nil {
		t.Fatal(err)
	}
	expect(t, got, p) // and not a purge of everything
}

func TestLostHistoryDropsEverything(t *testing.T) {
	t.Parallel()
	m := miniredis.RunT(t)
	_, got := subscribe(t, m.Addr())
	m.FlushAll()
	expect(t, got, Purge{Kind: All})
}
