package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
)

func oggPage(table []byte, data []byte) []byte {
	h := make([]byte, 27)
	copy(h, "OggS")
	h[26] = byte(len(table))
	return append(append(h, table...), data...)
}

func TestReadOpus(t *testing.T) {
	long := append([]byte{0xFC}, bytes.Repeat([]byte{7}, 299)...)
	var s []byte
	s = append(s, oggPage([]byte{8}, []byte("OpusHead"))...)
	s = append(s, oggPage([]byte{8}, []byte("OpusTags"))...)
	// One packet split over two pages, then a short one.
	s = append(s, oggPage([]byte{255}, long[:255])...)
	s = append(s, oggPage([]byte{45, 2}, append(bytes.Clone(long[255:]), 0xFC, 1))...)
	var got [][]byte
	if err := readOpus(bytes.NewReader(s), func(p []byte) error { got = append(got, p); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || !bytes.Equal(got[0], long) || !bytes.Equal(got[1], []byte{0xFC, 1}) {
		t.Fatalf("got %v", got)
	}
	for _, bad := range [][]byte{bytes.Repeat([]byte("x"), 40), s[:len(s)-1], oggPage([]byte{1}, []byte{0x18})} {
		if readOpus(bytes.NewReader(bad), func([]byte) error { return nil }) == nil {
			t.Fatal("bad stream accepted")
		}
	}
}

func TestNavidrome(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/rest/search3.view":
			w.Write([]byte(`{"subsonic-response":{"status":"ok","searchResult3":{"song":[{"id":"1","title":"A"},{"id":"2","title":"B"}]}}}`))
		case "/rest/getAlbum.view":
			w.Write([]byte(`{"subsonic-response":{"status":"ok","album":{"song":[{"id":"1"},{"id":"2"}]}}}`))
		case "/rest/getPlaylist.view":
			w.Write([]byte(`{"subsonic-response":{"status":"ok","playlist":{"name":"P","entry":[{"id":"1"},{"id":"2"}]}}}`))
		case "/rest/getPlaylists.view":
			w.Write([]byte(`{"subsonic-response":{"status":"ok","playlists":{"playlist":[{"id":"x","name":"P"}]}}}`))
		case "/rest/getCoverArt.view":
			w.Header().Set("Content-Type", "image/png")
			w.Write([]byte("img"))
		default:
			w.Write([]byte(`{"subsonic-response":{"status":"failed","error":{"message":"nope"}}}`))
		}
	}))
	n := newNavidrome(srv.URL+"/", "u", "p")
	ctx := context.Background()
	if c, err := n.candidates(ctx, "play", "p"); err != nil || len(c) != 3 || c[0].Value != "song:1" || c[2].Value != "playlist:x" {
		t.Fatal(c, err)
	}
	if c, err := n.candidates(ctx, "playlist", "zzz"); err != nil || len(c) != 0 {
		t.Fatal(c, err)
	}
	ps := &players{m: map[snowflake.ID]*player{}, navi: n}
	if a := ps.do("play", 9, 1, 7, "p"); a.fail || len(a.choices) != 3 || len(ps.m) != 0 {
		t.Fatal("several results must be offered, not played", a)
	}
	played := &player{channel: 1, connected: true, current: &Song{}, wake: make(chan struct{}, 1), poke: make(chan struct{}, 1)}
	ps.m[9] = played
	if a := ps.do("play", 9, 1, 7, "album:x"); !a.added || a.live || len(played.poke) != 1 || len(played.queue) != 2 || played.queue[1].By != 7 {
		t.Fatal("requester lost", a)
	}
	if s := queueText(played.queue); strings.Count(s, "par <@7>") != 2 {
		t.Fatal(s)
	}
	// Both layouts must serialize, and the card must carry its artwork.
	for _, a := range []answer{{text: "x", choices: []Choice{{"a", "song:1"}}}, card(&Song{Title: "A", Cover: "c"}, true, nil)} {
		u := a.update(n)
		body, err := json.Marshal(u)
		if err != nil {
			t.Fatal(err)
		}
		if a.title != "" && (len(u.Files) != 1 || !strings.Contains(string(body), "attachment://cover.png") || !strings.Contains(string(body), "Reprendre") || !strings.Contains(string(body), `"/add"`)) {
			t.Fatal(string(body))
		}
	}
	if s, err := n.resolve(ctx, "album:x"); err != nil || len(s.Songs) != 2 {
		t.Fatal(s, err)
	}
	if s, err := n.resolve(ctx, "playlist:x"); err != nil || s.Title != "P" || len(s.Songs) != 2 {
		t.Fatal(s, err)
	}
	if name, data, err := n.cover(ctx, "c"); err != nil || name != "cover.png" || string(data) != "img" {
		t.Fatal(name, err)
	}
	if _, err := n.stream(ctx, "x"); err == nil || !strings.Contains(err.Error(), "nope") {
		t.Fatal(err)
	}
	srv.Close()
	if _, err := n.resolve(ctx, "song:a"); err == nil || strings.Contains(err.Error(), "t=") {
		t.Fatal("token leak or no error:", err)
	}
}

func TestParsePrefix(t *testing.T) {
	for in, want := range map[string][2]string{
		";play a b":  {"play", "a b"},
		";PLAY\n a ": {"play", "a"},
		";help":      {"help", ""},
		";skip":      {"skip", ""},
		";)":         {},
		"; play a":   {},
		"play a":     {},
	} {
		name, arg, ok := parsePrefix(in)
		if name != want[0] || arg != want[1] || ok != (want[0] != "") {
			t.Errorf("%q: %q %q %v", in, name, arg, ok)
		}
	}
}

func TestAddWhileElsewhere(t *testing.T) {
	ps := &players{m: map[snowflake.ID]*player{}}
	stopped := false
	p := &player{channel: 1, connected: true, current: &Song{}, wake: make(chan struct{}, 1), stop: func() { stopped = true }}
	ps.m[9] = p
	if _, err := ps.add(9, 2, []Song{{ID: "a"}}); err == nil || stopped {
		t.Fatal("must refuse while playing elsewhere")
	}
	p.current = nil
	if started, err := ps.add(9, 2, []Song{{ID: "a"}}); err != nil || !started || !stopped || !p.ended || p.channel != 2 || len(p.queue) != 1 {
		t.Fatal("idle bot must move with its songs", err)
	}
}

func TestProgressBar(t *testing.T) {
	for _, c := range []struct {
		at    time.Duration
		total int
		want  string
	}{
		{0, 60, "●─────────────── `0:00 / 1:00`"},
		{30 * time.Second, 60, "━━━━━━━●──────── `0:30 / 1:00`"},
		{90 * time.Second, 60, "━━━━━━━━━━━━━━━● `1:00 / 1:00`"},
		{3661 * time.Second, 0, "`1:01:01`"},
	} {
		if got := progressBar(c.at, c.total); got != c.want {
			t.Errorf("%q, want %q", got, c.want)
		}
	}
}

type fakeRest struct {
	rest.Rest
	edits   []discord.MessageUpdate
	deleted []snowflake.ID
	err     error
}

func (f *fakeRest) UpdateMessage(_, _ snowflake.ID, m discord.MessageUpdate, _ ...rest.RequestOpt) (*discord.Message, error) {
	f.edits = append(f.edits, m)
	return nil, f.err
}

func (f *fakeRest) DeleteMessage(_, id snowflake.ID, _ ...rest.RequestOpt) error {
	f.deleted = append(f.deleted, id)
	return nil
}

func TestLiveCard(t *testing.T) {
	f := &fakeRest{}
	p := &player{current: &Song{Title: "A", Cover: "c"}}
	ps := &players{m: map[snowflake.ID]*player{9: p}, rest: f}
	files := []*discord.File{{Name: "cover.png"}}
	ps.shown(9, p.card(), &discord.Message{ID: 1, ChannelID: 5}, files)
	ps.shown(9, p.card(), &discord.Message{ID: 2, ChannelID: 5}, files)
	if p.live.id != 2 || len(f.deleted) != 1 || f.deleted[0] != 1 {
		t.Fatal("new card must replace the old one", p.live, f.deleted)
	}
	// Same artwork: no upload (navi is nil), attachment kept.
	ps.edit(p, p.live, p.card())
	if len(f.edits) != 1 || f.edits[0].Files != nil || f.edits[0].Attachments != nil || p.live.file != "cover.png" {
		t.Fatal("artwork must be kept", f.edits)
	}
	f.err = &rest.Error{Code: rest.JSONErrorCodeUnknownMessage}
	ps.edit(p, p.live, p.card())
	if p.live.id != 0 {
		t.Fatal("a deleted card must be forgotten")
	}
}

func TestHelpOutsideVoice(t *testing.T) {
	if a := (&players{}).do("help", 9, 0, 7, ""); a.fail || a.text != helpText {
		t.Fatal(a)
	}
}

func TestShuffle(t *testing.T) {
	var songs []Song
	for i := range 50 {
		songs = append(songs, Song{ID: string(rune('0' + i))})
	}
	p := &player{channel: 1, connected: true, current: &Song{}, queue: slices.Clone(songs), wake: make(chan struct{}, 1)}
	ps := &players{m: map[snowflake.ID]*player{9: p}}
	if a := ps.do("shuffle", 9, 1, 7, ""); a.fail || !a.shuffle || slices.Equal(p.queue, songs) {
		t.Fatal("queue not mixed")
	}
	if _, err := ps.add(9, 1, []Song{{ID: "new"}}); err != nil || len(p.queue) != 51 {
		t.Fatal(err)
	}
	for _, s := range songs {
		if !slices.Contains(p.queue, s) {
			t.Fatal("song lost", s.ID)
		}
	}
	before := slices.Clone(p.queue)
	if a := ps.do("shuffle", 9, 1, 7, ""); a.shuffle || !slices.Equal(p.queue, before) {
		t.Fatal("turning off must keep the order")
	}
}

func TestAddModal(t *testing.T) {
	body, err := json.Marshal(addModal())
	if err != nil || !strings.Contains(string(body), `"custom_id":"recherche"`) {
		t.Fatal(string(body), err)
	}
}
