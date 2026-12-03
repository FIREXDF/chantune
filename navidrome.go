package main

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/disgoorg/snowflake/v2"
)

type Song struct {
	ID       string       `json:"id"`
	Title    string       `json:"title"`
	Artist   string       `json:"artist"`
	Cover    string       `json:"coverArt"`
	Duration int          `json:"duration"` // seconds
	By       snowflake.ID `json:"-"`        // who asked for it
}

func (s Song) String() string {
	if s.Artist == "" {
		return s.Title
	}
	return s.Title + " — " + s.Artist
}

type Album struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Artist string `json:"artist"`
	Cover  string `json:"coverArt"`
	Songs  []Song `json:"song"`
}

type Playlist struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Cover string `json:"coverArt"`
	Songs []Song `json:"entry"`
}

type subsonicResponse struct {
	Status string `json:"status"`
	Error  struct {
		Message string `json:"message"`
	} `json:"error"`
	Search struct {
		Songs  []Song  `json:"song"`
		Albums []Album `json:"album"`
	} `json:"searchResult3"`
	Album     Album    `json:"album"`
	Playlist  Playlist `json:"playlist"`
	Playlists struct {
		List []Playlist `json:"playlist"`
	} `json:"playlists"`
	Song Song `json:"song"`
}

type Navidrome struct {
	base, user, password string
	http                 *http.Client
}

func newNavidrome(base, user, password string) *Navidrome {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.ResponseHeaderTimeout = 30 * time.Second
	// No global timeout: a track download may stay open for minutes.
	return &Navidrome{strings.TrimRight(base, "/"), user, password, &http.Client{Transport: t}}
}

func (n *Navidrome) get(ctx context.Context, endpoint string, q url.Values) (*http.Response, error) {
	salt := rand.Text()
	sum := md5.Sum([]byte(n.password + salt))
	q.Set("u", n.user)
	q.Set("s", salt)
	q.Set("t", hex.EncodeToString(sum[:]))
	q.Set("v", "1.16.1")
	q.Set("c", "chantune")
	q.Set("f", "json")

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, n.base+"/rest/"+endpoint+"?"+q.Encode(), nil)
	if err != nil {
		return nil, errors.New("NAVIDROME_URL invalide")
	}
	res, err := n.http.Do(req)
	if err != nil {
		// url.Error prints the URL, which holds the login token.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		res.Body.Close()
		return nil, fmt.Errorf("navidrome: HTTP %d", res.StatusCode)
	}
	return res, nil
}

func decode(r io.Reader) (*subsonicResponse, error) {
	var body struct {
		R subsonicResponse `json:"subsonic-response"`
	}
	if err := json.NewDecoder(r).Decode(&body); err != nil {
		return nil, fmt.Errorf("réponse navidrome illisible: %w", err)
	}
	if body.R.Status != "ok" {
		return nil, fmt.Errorf("navidrome: %s", body.R.Error.Message)
	}
	return &body.R, nil
}

func (n *Navidrome) call(ctx context.Context, endpoint string, q url.Values) (*subsonicResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	res, err := n.get(ctx, endpoint, q)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	return decode(res.Body)
}

func (n *Navidrome) search(ctx context.Context, query string) ([]Song, []Album, error) {
	r, err := n.call(ctx, "search3.view", url.Values{
		"query": {query}, "songCount": {"13"}, "albumCount": {"6"}, "artistCount": {"0"},
	})
	if err != nil {
		return nil, nil, err
	}
	return r.Search.Songs, r.Search.Albums, nil
}

func (n *Navidrome) playlists(ctx context.Context) ([]Playlist, error) {
	r, err := n.call(ctx, "getPlaylists.view", url.Values{})
	if err != nil {
		return nil, err
	}
	return r.Playlists.List, nil
}

// Found is what a /play request points to.
type Found struct {
	Title, Cover string
	Songs        []Song
}

// Choice is one search result; Value is what resolve reads.
type Choice struct{ Label, Value string }

// candidates searches songs, albums and playlists ("play"), or only one kind.
// A list can come with an error when only one of the two searches failed.
func (n *Navidrome) candidates(ctx context.Context, kind, q string) ([]Choice, error) {
	var out []Choice
	var errSearch, errLists error
	if q != "" && kind != "playlist" {
		songs, albums, err := n.search(ctx, q)
		errSearch = err
		if kind == "play" {
			for _, s := range songs {
				out = append(out, Choice{s.String(), "song:" + s.ID})
			}
		}
		for _, a := range albums {
			out = append(out, Choice{"Album : " + a.Name + " — " + a.Artist, "album:" + a.ID})
		}
	}
	if kind != "album" {
		lists, err := n.playlists(ctx)
		errLists = err
		for _, l := range lists {
			if strings.Contains(strings.ToLower(l.Name), strings.ToLower(q)) {
				out = append(out, Choice{"Playlist : " + l.Name, "playlist:" + l.ID})
			}
		}
	}
	// Discord shows 25 choices at most.
	return out[:min(25, len(out))], errors.Join(errSearch, errLists)
}

// resolve reads a Choice value: "song:ID", "album:ID" or "playlist:ID".
func (n *Navidrome) resolve(ctx context.Context, value string) (Found, error) {
	if id, ok := strings.CutPrefix(value, "song:"); ok {
		r, err := n.call(ctx, "getSong.view", url.Values{"id": {id}})
		if err != nil {
			return Found{}, err
		}
		return Found{r.Song.String(), r.Song.Cover, []Song{r.Song}}, nil
	}
	if id, ok := strings.CutPrefix(value, "album:"); ok {
		r, err := n.call(ctx, "getAlbum.view", url.Values{"id": {id}})
		if err != nil {
			return Found{}, err
		}
		return Found{r.Album.Name + " — " + r.Album.Artist, r.Album.Cover, r.Album.Songs}, nil
	}
	if id, ok := strings.CutPrefix(value, "playlist:"); ok {
		r, err := n.call(ctx, "getPlaylist.view", url.Values{"id": {id}})
		if err != nil {
			return Found{}, err
		}
		return Found{r.Playlist.Name, r.Playlist.Cover, r.Playlist.Songs}, nil
	}
	return Found{}, errors.New("choix inconnu")
}

// cover downloads an artwork and names the file after its image type.
func (n *Navidrome) cover(ctx context.Context, id string) (string, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	res, err := n.get(ctx, "getCoverArt.view", url.Values{"id": {id}, "size": {"500"}})
	if err != nil {
		return "", nil, err
	}
	defer res.Body.Close()
	ext, ok := strings.CutPrefix(strings.Split(res.Header.Get("Content-Type"), ";")[0], "image/")
	if !ok {
		return "", nil, errors.New("navidrome: pas de pochette")
	}
	const limit = 8 << 20 // under Discord's upload limit
	data, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err == nil && len(data) > limit {
		err = errors.New("pochette trop lourde")
	}
	return "cover." + ext, data, err
}

// stream asks Navidrome for Ogg Opus, the format Discord plays as is.
func (n *Navidrome) stream(ctx context.Context, id string) (io.ReadCloser, error) {
	res, err := n.get(ctx, "stream.view", url.Values{
		"id": {id}, "format": {"opus"}, "maxBitRate": {"128"},
	})
	if err != nil {
		return nil, err
	}
	// Subsonic reports errors as JSON with HTTP 200.
	if strings.HasPrefix(res.Header.Get("Content-Type"), "application/json") {
		defer res.Body.Close()
		if _, err := decode(res.Body); err != nil {
			return nil, err
		}
		return nil, errors.New("navidrome: pas de flux audio")
	}
	return res.Body, nil
}
