//go:build !windows

package internal

import (
	"bufio"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeMPV answers the IPC commands of the playlist controller by mpv's rules:
// rows of a playlist file are only playable if load-unsafe-playlists was on
// while mpv read the file, and an idle mpv has playlist-pos -1 and no path.
type fakeMPV struct {
	socket string

	mu       sync.Mutex
	rows     []fakeMPVRow
	pos      int
	props    map[string]interface{}
	loadfile []string
}

type fakeMPVRow struct {
	url      string
	playable bool
}

func startFakeMPV(t *testing.T, rows []fakeMPVRow, pos int) *fakeMPV {
	t.Helper()
	// t.TempDir can be too long for a socket path.
	dir, err := os.MkdirTemp("", "curd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	m := &fakeMPV{
		socket: filepath.Join(dir, "mpv.sock"),
		rows:   rows,
		pos:    pos,
		props:  map[string]interface{}{"pid": 1, "pause": false, "load-unsafe-playlists": false},
	}
	ln, err := net.Listen("unix", m.socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go m.serve(conn)
		}
	}()
	return m
}

func (m *fakeMPV) serve(conn net.Conn) {
	defer conn.Close()
	lines := bufio.NewScanner(conn)
	for lines.Scan() {
		var req struct {
			Command []interface{} `json:"command"`
			ID      int64         `json:"request_id"`
		}
		if json.Unmarshal(lines.Bytes(), &req) != nil {
			return
		}
		data, errText := m.run(req.Command)
		reply, _ := json.Marshal(map[string]interface{}{"request_id": req.ID, "error": errText, "data": data})
		if _, err := conn.Write(append(reply, '\n')); err != nil {
			return
		}
	}
}

func (m *fakeMPV) run(cmd []interface{}) (interface{}, string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	arg := func(i int) string { s, _ := cmd[i].(string); return s }
	switch arg(0) {
	case "get_property":
		switch arg(1) {
		case "playlist-pos":
			return m.pos, "success"
		case "playlist-count":
			return len(m.rows), "success"
		case "path":
			if m.pos >= 0 {
				return m.rows[m.pos].url, "success"
			}
		}
		if v, ok := m.props[arg(1)]; ok {
			return v, "success"
		}
		return nil, "property unavailable"
	case "set_property":
		m.props[arg(1)] = cmd[2]
	case "loadlist":
		raw, err := os.ReadFile(arg(1))
		if err != nil {
			return nil, "error running command"
		}
		for _, line := range strings.Split(string(raw), "\n") {
			if line != "" && !strings.HasPrefix(line, "#") {
				m.rows = append(m.rows, fakeMPVRow{url: line, playable: m.props["load-unsafe-playlists"] == true})
			}
		}
	case "loadfile":
		m.loadfile = append(m.loadfile, arg(1))
	}
	return nil, "success"
}

func TestPlaceholderRowsArePlayable(t *testing.T) {
	for _, configured := range []bool{false, true} {
		mpv := startFakeMPV(t, []fakeMPVRow{{url: "https://example.test/1.m3u8", playable: true}}, 0)
		mpv.props["load-unsafe-playlists"] = configured
		c := &MPVPlaylistController{config: &CurdConfig{StoragePath: t.TempDir()}, anime: &Anime{}, socket: mpv.socket}

		if err := c.loadTitledPlaceholders([]playlistSlot{{Episode: 2}, {Episode: 3}}, false); err != nil {
			t.Fatal(err)
		}

		if len(mpv.rows) != 3 {
			t.Fatalf("rows = %v, want 3", mpv.rows)
		}
		for _, row := range mpv.rows {
			if !row.playable {
				t.Errorf("mpv would refuse to play %s", row.url)
			}
		}
		if got := mpv.props["load-unsafe-playlists"]; got != configured {
			t.Errorf("load-unsafe-playlists = %v afterwards, want the user's %v", got, configured)
		}
	}
}

func TestIdleMPVDoesNotJumpToFirstEpisode(t *testing.T) {
	rows := []fakeMPVRow{{url: placeholderURL(1)}, {url: placeholderURL(2)}, {url: "https://example.test/3.m3u8"}}
	mpv := startFakeMPV(t, rows, -1)
	withProvider(t, &fakePlaybackProvider{
		episodeListByMode: map[string][]string{"sub": {"1", "2", "3"}},
		linksByMode:       map[string][]string{"sub": {"https://example.test/1.m3u8"}},
	})
	done := make(chan struct{})
	c := &MPVPlaylistController{
		config:         &CurdConfig{StoragePath: t.TempDir(), SubOrDub: "sub"},
		anime:          &Anime{TotalEpisodes: 3, Ep: Episode{Number: 3}},
		socket:         mpv.socket,
		done:           done,
		slots:          []playlistSlot{{Episode: 1}, {Episode: 2}, {Episode: 3}},
		lastPos:        2,
		built:          true,
		preferredMode:  "sub",
		currentMode:    "sub",
		currentPlaying: 3,
		episodeNums:    []int{1, 2, 3},
	}
	setPlaylistControllerActive(c)
	t.Cleanup(func() { clearPlaylistControllerActive(c) })
	t.Cleanup(endMPVPlaylistSwitch)

	stopped := make(chan struct{})
	go func() {
		c.watchPlaylistSelection()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		close(done)
		t.Error("the watcher kept running after the last episode ended")
	}

	if MPVPlaylistActive() {
		t.Error("the TUI did not get control back after the last episode")
	}
	mpv.mu.Lock()
	defer mpv.mu.Unlock()
	if len(mpv.loadfile) > 0 {
		t.Errorf("loaded %v after the last episode", mpv.loadfile)
	}
}

func TestStoppedMPVIsLeftAlone(t *testing.T) {
	mpv := startFakeMPV(t, nil, -1)
	done := make(chan struct{})
	c := &MPVPlaylistController{
		config:         &CurdConfig{SubOrDub: "sub"},
		anime:          &Anime{TotalEpisodes: 3, Ep: Episode{Number: 1}},
		socket:         mpv.socket,
		done:           done,
		slots:          []playlistSlot{{Episode: 1}, {Episode: 2}, {Episode: 3}},
		built:          true,
		preferredMode:  "sub",
		currentPlaying: 1,
		episodeNums:    []int{1, 2, 3},
	}
	time.AfterFunc(time.Second, func() { close(done) })
	c.watchPlaylistSelection()

	if c.yielded.Load() || len(mpv.loadfile) > 0 {
		t.Errorf("yielded=%v loaded=%v after the user stopped mpv", c.yielded.Load(), mpv.loadfile)
	}
}
