package discord

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"media-rpc/config"
	"media-rpc/media"
)

const (
	opHandshake = 0
	opFrame     = 1
)

const (
	// Discord looks up external images on every SET_ACTIVITY and stops
	// answering if that happens too often, so unchanged activity is only
	// resent this often (enough to recover art Discord dropped).
	refreshInterval = time.Minute
	// Position readings jitter between polls; a bigger jump is a real seek.
	seekTolerance = 3 * time.Second
)

type RPC struct {
	mu          sync.Mutex
	appID       string
	c           packetConn
	pid         int
	nonce       atomic.Int64
	playerIcons map[string]string
	smallIcon   string

	// What was last sent, and on which connection. Guarded by mu.
	lastConn packetConn
	lastInfo *media.Info // nil = cleared
	lastSent time.Time
}

func New(cfg *config.Config) *RPC {
	icons := cfg.PlayerIcons
	if icons == nil {
		icons = map[string]string{}
	}
	return &RPC{
		appID:       cfg.AppID,
		pid:         os.Getpid(),
		playerIcons: icons,
		smallIcon:   cfg.SmallIcon,
	}
}

var debugMode = os.Getenv("MEDIA_RPC_DEBUG") == "1"

func (r *RPC) SetActivity(info media.Info) {
	r.mu.Lock()
	needsConnect := r.c == nil
	r.mu.Unlock()

	if needsConnect {
		c := r.connect()
		r.mu.Lock()
		if r.c == nil {
			r.c = c
		} else if c != nil {
			c.close()
		}
		r.mu.Unlock()
	}

	r.mu.Lock()
	c := r.c
	unchanged := c != nil && r.lastConn == c && r.lastInfo != nil &&
		sameActivity(*r.lastInfo, info) && time.Since(r.lastSent) < refreshInterval
	r.mu.Unlock()
	if c == nil || unchanged {
		return
	}
	payload := r.buildSetActivity(&info)
	if debugMode {
		log.Printf("[debug] player=%s artURL=%q duration=%s\n", info.Player, info.ArtURL, info.Duration)
		log.Printf("[debug] payload=%s\n", payload)
	}
	if err := c.sendPacket(opFrame, payload); err != nil {
		log.Println("discord: send failed, reconnecting next tick:", err)
		r.mu.Lock()
		if r.c == c {
			r.c.close()
			r.c = nil
		}
		r.mu.Unlock()
		return
	}
	r.markSent(c, &info)
}

func (r *RPC) markSent(c packetConn, info *media.Info) {
	r.mu.Lock()
	r.lastConn, r.lastInfo, r.lastSent = c, info, time.Now()
	r.mu.Unlock()
}

// sameActivity reports whether b would look the same as a on Discord.
func sameActivity(a, b media.Info) bool {
	shift := a.StartedAt.Sub(b.StartedAt)
	if shift < -seekTolerance || shift > seekTolerance {
		return false
	}
	a.StartedAt = b.StartedAt
	return a == b
}

func (r *RPC) Clear() {
	r.mu.Lock()
	c := r.c
	alreadyClear := c != nil && r.lastConn == c && r.lastInfo == nil
	r.mu.Unlock()
	if c == nil || alreadyClear {
		return
	}
	payload := r.buildClearActivity()
	if err := c.sendPacket(opFrame, payload); err != nil {
		r.mu.Lock()
		if r.c == c {
			r.c.close()
			r.c = nil
		}
		r.mu.Unlock()
		return
	}
	r.markSent(c, nil)
}

func (r *RPC) connect() packetConn {
	// try standard Discord IPC
	if c, err := dialIPCConn(); err == nil {
		if err := handshake(c, r.appID); err == nil {
			go drain(c, &r.mu, &r.c)
			return c
		}
		c.close()
	}
	// try arpc (Vencord / arrpc WebSocket bridge)
	if c := dialArpc(r.appID); c != nil {
		go drain(c, &r.mu, &r.c)
		return c
	}
	return nil
}

// MaintainConnection runs in the background and keeps the Discord connection alive.
// It reconnects whenever the connection is nil, so media-rpc stays ready regardless
// of whether Discord was running at startup or restarted later.
func (r *RPC) MaintainConnection() {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		r.mu.Lock()
		needsConnect := r.c == nil
		r.mu.Unlock()
		if !needsConnect {
			continue
		}
		c := r.connect()
		r.mu.Lock()
		if r.c == nil {
			r.c = c
		} else if c != nil {
			c.close()
		}
		r.mu.Unlock()
	}
}

func dialArpc(appID string) packetConn {
	ws, _, err := websocket.DefaultDialer.Dial("ws://127.0.0.1:1337/?v=1", nil)
	if err != nil {
		return nil
	}
	c := &wsConn{c: ws}
	if err := handshake(c, appID); err != nil {
		c.close()
		return nil
	}
	return c
}

func handshake(c packetConn, appID string) error {
	hs, _ := json.Marshal(map[string]any{"v": 1, "client_id": appID})
	if err := c.sendPacket(opHandshake, hs); err != nil {
		return err
	}
	type recvResult struct {
		data []byte
		err  error
	}
	ch := make(chan recvResult, 1)
	go func() {
		_, data, err := c.recvPacket()
		ch <- recvResult{data, err}
	}()
	var r recvResult
	select {
	case r = <-ch:
	case <-time.After(5 * time.Second):
		c.close()
		return fmt.Errorf("handshake timeout")
	}
	if r.err != nil {
		return r.err
	}
	var resp struct {
		Evt string `json:"evt"`
	}
	if err := json.Unmarshal(r.data, &resp); err != nil {
		return err
	}
	if resp.Evt != "READY" {
		return fmt.Errorf("expected READY, got %q", resp.Evt)
	}
	return nil
}

// drain continuously reads and discards Discord responses so the socket buffer
// never fills. Clears the connection on error so the next send triggers reconnect.
func drain(c packetConn, mu *sync.Mutex, slot *packetConn) {
	for {
		_, data, err := c.recvPacket()
		if debugMode && err == nil {
			log.Printf("[debug] reply=%s\n", data)
		}
		if err != nil {
			mu.Lock()
			if *slot == c {
				*slot = nil
			}
			mu.Unlock()
			return
		}
	}
}

type rpcFrame struct {
	Cmd   string `json:"cmd"`
	Args  any    `json:"args"`
	Nonce string `json:"nonce"`
}

type activityPayload struct {
	PID      int      `json:"pid"`
	Activity *activity `json:"activity"`
}

type activity struct {
	Type       int         `json:"type"`             // 2 = Listening to
	Details    string      `json:"details,omitempty"`
	State      string      `json:"state,omitempty"`
	// StatusDisplayType picks the text shown under the username in the member
	// list: 0 = app name (Discord's default), 1 = State, 2 = Details.
	StatusDisplayType int `json:"status_display_type,omitempty"`
	Assets     *imgAssets  `json:"assets,omitempty"`
	Timestamps *timestamps `json:"timestamps,omitempty"`
}

type imgAssets struct {
	LargeImage string `json:"large_image,omitempty"`
	LargeText  string `json:"large_text,omitempty"`
	SmallImage string `json:"small_image,omitempty"`
	SmallText  string `json:"small_text,omitempty"`
}

type timestamps struct {
	Start int64 `json:"start,omitempty"`
	End   int64 `json:"end,omitempty"`
}

func (r *RPC) buildSetActivity(info *media.Info) []byte {
	act := activity{
		Type:    2, // Listening to
		Details: info.Title,
		State:   stateLabel(info),
	}
	if act.State != "" {
		act.StatusDisplayType = 1 // show the artist in the member list
	}

	if !info.StartedAt.IsZero() {
		ts := &timestamps{Start: info.StartedAt.Unix()}
		end := info.StartedAt.Add(info.Duration)
		// Only set end if duration is known and position hasn't overshot it (seek edge case)
		if info.Duration > 0 && end.After(info.StartedAt) {
			ts.End = end.Unix()
		}
		act.Timestamps = ts
	}

	smallImg, smallTip := r.resolveSmallIcon(info.Player)
	if strings.HasPrefix(info.ArtURL, "http") {
		act.Assets = &imgAssets{
			LargeImage: info.ArtURL,
			LargeText:  info.Album,
			SmallImage: smallImg,
			SmallText:  smallTip,
		}
	} else if info.Album != "" || smallImg != "" {
		act.Assets = &imgAssets{
			LargeText:  info.Album,
			SmallImage: smallImg,
			SmallText:  smallTip,
		}
	}

	data, _ := json.Marshal(rpcFrame{
		Cmd:   "SET_ACTIVITY",
		Args:  activityPayload{PID: r.pid, Activity: &act},
		Nonce: fmt.Sprintf("%d", r.nonce.Add(1)),
	})
	return data
}

// resolveSmallIcon returns the icon URL/key and tooltip for the small overlay image.
// Priority: player_icons config → smallIcon default → empty (no small image).
func (r *RPC) resolveSmallIcon(player string) (url, tip string) {
	player = strings.ToLower(player)
	if u, ok := r.playerIcons[player]; ok && u != "" {
		return u, capitalize(player)
	}
	return r.smallIcon, capitalize(player)
}

func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// stateLabel combines artist and album into a single Discord state line.
func stateLabel(info *media.Info) string {
	switch {
	case info.Artist != "" && info.Album != "":
		return info.Artist //+ " · " + info.Album
	case info.Artist != "":
		return info.Artist
	default:
		return info.Album
	}
}

func (r *RPC) buildClearActivity() []byte {
	data, _ := json.Marshal(rpcFrame{
		Cmd:   "SET_ACTIVITY",
		Args:  activityPayload{PID: r.pid, Activity: nil},
		Nonce: fmt.Sprintf("%d", r.nonce.Add(1)),
	})
	return data
}
