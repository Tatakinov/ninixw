package sakura

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"uuid"

	"ninixw-core/ghost"
	"ninixw-core/interfaces"
	"ninixw-core/log"
	"ninixw-core/path"
	"ninixw-core/sakurascript"
	"ninixw-core/sstp"
	"ninixw-core/structs"
	"ninixw-core/utils"
	"ninixw-core/version"
	"ninixw-core/with_mutex"
)

const kBalloonTimeout = 15

type script struct {
	Data string
	Embed bool
}

type Rect struct {
	X int
	Y int
	W int
	H int
}

const kMonitor = "monitor"
const kSurface = "surface"
const kBalloon = "balloon"
const kBalloonOffset = "balloon_offset"

type rectKey struct {
	side int
	kind string
}

type rectInfo struct {
	m sync.RWMutex
	rect map[rectKey]Rect
}

type directionInfo struct {
	m sync.RWMutex
	direction map[int]bool
}

type animationTimer struct {
	T *time.Ticker
	ID string
}

type Sakura struct {
	shiori shiori
	ao ao
	ai ai
	current_shell string
	current_balloon string
	parent interfaces.IBaseware
	alive bool
	quit chan struct{}
	script_ch chan script
	last_script string
	timer_ch with_mutex.WithMutex[string, func()]
	wait_timer *time.Timer
	animation_timer animationTimer
	balloon_timeout int
	quick_section bool
	paused bool
	uuid string
	uuid_ao string
	uuid_ai string
	side int
	sync_side []int
	rect with_mutex.WithMutex[rectKey, Rect]
	direction_info directionInfo
	http_client *http.Client
	http_cancel with_mutex.WithMutex[string, context.CancelFunc]
	is_menu_opening atomic.Bool
	communicate_info map[int]string
}

func toSide(side int) string {
	switch side {
	case 0:
		return "sakura"
	case 1:
		return "kero"
	default:
		return "char" + strconv.Itoa(side)
	}
}

func NewSakura(b interfaces.IBaseware, ghost ghost.Ghost, shell string, balloon ghost.Balloon, u string) (*Sakura, error) {
	shiori, err := newShiori(ghost)
	if err != nil {
		return &Sakura{}, err
	}
	ao, err := newAo(ghost.Shells[shell])
	if err != nil {
		shiori.process.Stop()
		return &Sakura{}, err
	}
	ai, err := newAi(balloon)
	if err != nil {
		shiori.process.Stop()
		ao.process.Stop()
		return &Sakura{}, err
	}
	u_ao := uuid.New().String()
	u_ai := uuid.New().String()
	s := &Sakura{
		shiori: shiori,
		ao: ao,
		ai: ai,
		current_shell: shell,
		current_balloon: balloon.Key,
		parent: b,
		alive: true,
		quit: make(chan struct{}),
		script_ch: make(chan script, 100),
		last_script: "",
		timer_ch: with_mutex.NewWithMutex[string, func()](),
		wait_timer: time.NewTimer(1 * time.Second),
		animation_timer: animationTimer{ T: time.NewTicker(1 * time.Second), ID: "" },
		balloon_timeout: kBalloonTimeout,
		quick_section: false,
		paused: false,
		uuid: u,
		uuid_ao: u_ao,
		uuid_ai: u_ai,
		side: -1, // 後にchangeSideで確実にsideを変えるため負の数を指定
		sync_side: make([]int, 0),
		rect: with_mutex.NewWithMutex[rectKey, Rect](),
		direction_info: directionInfo{ m: sync.RWMutex{}, direction: make(map[int]bool) },
		http_client: &http.Client{},
		http_cancel: with_mutex.NewWithMutex[string, context.CancelFunc](),
		is_menu_opening: atomic.Bool{},
		communicate_info: make(map[int]string),
	}
	s.wait_timer.Stop()
	s.animation_timer.T.Stop()
	err = s.startServer()
	if err != nil {
		s.Stop()
		return &Sakura{}, err
	}

	s.ao.Request("NOTIFY", "Initialize", path.AppendDirSeparator(s.ao.Path), "AO")
	s.ao.Request("NOTIFY", "BasewareVersion", "ninixw", version.Version)
	s.ao.Request("NOTIFY", "Endpoint", filepath.Join(path.SockDir(), s.uuid), s.uuid_ao)
	s.ai.Request("NOTIFY", "Initialize", path.AppendDirSeparator(s.ai.Path), "AI")
	s.ai.Request("NOTIFY", "BasewareVersion", "ninixw", version.Version)
	s.ai.Request("NOTIFY", "Endpoint", filepath.Join(path.SockDir(), s.uuid), s.uuid_ai)
	s.OnConfigurationChanged()

	return s, nil
}

func (s *Sakura) startServer() error {
	p := filepath.Join(path.SockDir(), s.uuid)
	server, err := net.Listen("unix", p)
	if err != nil {
		return err
	}
	go func() {
		<- s.quit
		server.Close()
		os.Remove(p)
	}()
	go sstp.HandleSSTP(s, server)
	return nil
}

func (s *Sakura) fromAo(req sstp.SstpRequest) bool {
	return s.uuid_ao == req.Header["Ao"]
}

func (s *Sakura) fromAi(req sstp.SstpRequest) bool {
	return s.uuid_ai == req.Header["Ai"]
}

func (s *Sakura) ProcessSSTP(r sstp.IRequest) sstp.Response {
	req, err := r.Sstp()
	if err != nil {
		log.Println(err)
		return sstp.NewResponse(400, "Bad Request", sstp.NewSSTPHeader(req.KeepAlive()), "", sstp.Proto{ Name: "SSTP", Version: "1.4" })
	}
	switch req.Method {
	case "NOTIFY", "SEND":
		event, _ := req.Header["Event"]
		option := fmt.Sprintf(",%s,", req.Header["Option"])
		o := make(map[string]struct{})
		for _, v := range []string{ "nodescript", "notranslate", "hideon204" } {
			if !strings.Contains(option, fmt.Sprintf(",%s,", v)) {
				continue
			}
			o[v] = struct{}{}
		}
		if event != "" {
			script := s.SendEvent(structs.Event{ Method: "GET", Option: o, Event: event, Reference: req.Reference })
			if script != "" {
				header := sstp.NewSSTPHeader(req.KeepAlive())
				header["Script"] = script
				return sstp.NewResponse(200, "OK", header, "", sstp.Proto{ Name: "SSTP", Version: "1.4" })
			}
		} else {
			// TODO ifghost
			data, _ := req.Script[""]
			if data != "" {
				s.script_ch <- script{ Data: data, Embed: false }
				s.parent.AppendScriptLog("info", structs.LogData{
					Time: time.Now(),
					Ghost: s.shiori.Descript["name"],
					Status: make(map[string]struct{}),
					Script: data,
				})
			}
		}
	case "EXECUTE":
		command, ok := req.Header["Command"]
		if !ok {
			return sstp.NewResponse(400, "Bad Request", sstp.NewSSTPHeader(req.KeepAlive()), "", sstp.Proto{ Name: "SSTP", Version: "1.4" })
		}
		switch command {
		case "UpdateMonitorRect", "UpdateSurfaceRect", "UpdateBalloonRect":
			if len(req.Reference) != 5 {
				return sstp.NewResponse(400, "Bad Request", sstp.NewSSTPHeader(req.KeepAlive()), "", sstp.Proto{ Name: "SSTP", Version: "1.4" })
			}
			kind := kBalloon
			switch command {
			case "UpdateMonitorRect", "UpdateSurfaceRect":
				if !s.fromAo(req) {
					return sstp.NewResponse(400, "Bad Request", sstp.NewSSTPHeader(req.KeepAlive()), "", sstp.Proto{ Name: "SSTP", Version: "1.4" })
				}
				if command == "UpdateMonitorRect" {
					kind = kMonitor
				} else {
					kind = kSurface
				}
			case "UpdateBalloonRect":
				if !s.fromAi(req) {
					return sstp.NewResponse(400, "Bad Request", sstp.NewSSTPHeader(req.KeepAlive()), "", sstp.Proto{ Name: "SSTP", Version: "1.4" })
				}
			}
			side, err := strconv.Atoi(req.Reference[0])
			if err != nil {
				log.Println(err)
				return sstp.NewResponse(400, "Bad Request", sstp.NewSSTPHeader(req.KeepAlive()), "", sstp.Proto{ Name: "SSTP", Version: "1.4" })
			}
			x, err := strconv.Atoi(req.Reference[1])
			if err != nil {
				log.Println(err)
				return sstp.NewResponse(400, "Bad Request", sstp.NewSSTPHeader(req.KeepAlive()), "", sstp.Proto{ Name: "SSTP", Version: "1.4" })
			}
			y, err := strconv.Atoi(req.Reference[2])
			if err != nil {
				log.Println(err)
				return sstp.NewResponse(400, "Bad Request", sstp.NewSSTPHeader(req.KeepAlive()), "", sstp.Proto{ Name: "SSTP", Version: "1.4" })
			}
			w, err := strconv.Atoi(req.Reference[3])
			if err != nil {
				log.Println(err)
				return sstp.NewResponse(400, "Bad Request", sstp.NewSSTPHeader(req.KeepAlive()), "", sstp.Proto{ Name: "SSTP", Version: "1.4" })
			}
			h, err := strconv.Atoi(req.Reference[4])
			if err != nil {
				log.Println(err)
				return sstp.NewResponse(400, "Bad Request", sstp.NewSSTPHeader(req.KeepAlive()), "", sstp.Proto{ Name: "SSTP", Version: "1.4" })
			}
			s.rect.Lock(func(m map[rectKey]Rect) {
				m[rectKey{ side: side, kind: kind }] = Rect{ X: x, Y: y, W: w, H: h }
			})
		case "RaiseBalloon":
			if !s.fromAo(req) {
				return sstp.NewResponse(400, "Bad Request", sstp.NewSSTPHeader(req.KeepAlive()), "", sstp.Proto{ Name: "SSTP", Version: "1.4" })
			}
			side, err := strconv.Atoi(req.Reference[0])
			if err != nil {
				log.Println(err)
				break
			}
			s.ai.Request("NOTIFY", "Raise", strconv.Itoa(side))
		case "RaiseSurface":
			if !s.fromAi(req) {
				return sstp.NewResponse(400, "Bad Request", sstp.NewSSTPHeader(req.KeepAlive()), "", sstp.Proto{ Name: "SSTP", Version: "1.4" })
			}
			side, err := strconv.Atoi(req.Reference[0])
			if err != nil {
				log.Println(err)
				break
			}
			s.ao.Request("NOTIFY", "Raise", strconv.Itoa(side))
		case "ResetBalloonPosition":
			if !s.fromAo(req) && !s.fromAi(req) {
				return sstp.NewResponse(400, "Bad Request", sstp.NewSSTPHeader(req.KeepAlive()), "", sstp.Proto{ Name: "SSTP", Version: "1.4" })
			}
			side, err := strconv.Atoi(req.Reference[0])
			if err != nil {
				log.Println(err)
				return sstp.NewResponse(400, "Bad Request", sstp.NewSSTPHeader(req.KeepAlive()), "", sstp.Proto{ Name: "SSTP", Version: "1.4" })
			}
			var ok bool
			var monitor Rect
			var surface Rect
			var balloon Rect
			var offset Rect
			s.rect.RLock(func(m map[rectKey]Rect) {
				monitor, ok = m[rectKey{ side: side, kind: kMonitor }]
				if !ok {
					return
				}
				surface, ok = m[rectKey{ side: side, kind: kSurface }]
				if !ok {
					return
				}
				balloon, ok = m[rectKey{ side: side, kind: kBalloon }]
				if !ok {
					return
				}
				// offsetは無くても良い
				offset, _ = m[rectKey{ side: side, kind: kBalloonOffset }]
			})
			if !ok {
				return sstp.NewResponse(204, "No Content", sstp.NewSSTPHeader(req.KeepAlive()), "", sstp.Proto{ Name: "SSTP", Version: "1.4" })
			}
			s.direction_info.m.RLock()
			direction, ok := s.direction_info.direction[side]
			s.direction_info.m.RUnlock()
			lx := surface.X - balloon.W + offset.X
			rx := surface.X + surface.W - offset.X
			x := 0
			if direction {
				if rx + balloon.W > monitor.X + monitor.W && lx >= monitor.X {
					direction = !direction
				}
			} else {
				if rx + balloon.W <= monitor.X + monitor.W && lx < monitor.X {
					direction = !direction
				}
			}
			if direction {
				if rx + balloon.W > monitor.X + monitor.W {
					rx = monitor.X + monitor.W - balloon.W
				}
				x = rx
			} else {
				if lx < monitor.X {
					lx = monitor.X
				}
				x = lx
			}
			y := surface.Y + offset.Y
			var i_direction string
			if direction {
				i_direction = "1"
			} else {
				i_direction = "0"
			}
			s.direction_info.m.Lock()
			s.direction_info.direction[side] = direction
			s.direction_info.m.Unlock()
			s.ai.Request("NOTIFY", "SetDirection", strconv.Itoa(side), i_direction)
			s.ai.Request("NOTIFY", "SetPosition", strconv.Itoa(side), strconv.Itoa(x - monitor.X), strconv.Itoa(y - monitor.Y), strconv.Itoa(monitor.X), strconv.Itoa(monitor.Y))
		case "AnalyzeFileMagic":
			if !s.fromAo(req) && !s.fromAi(req) {
				return sstp.NewResponse(400, "Bad Request", sstp.NewSSTPHeader(req.KeepAlive()), "", sstp.Proto{ Name: "SSTP", Version: "1.4" })
			}
			if len(req.Reference) <= 1 {
				return sstp.NewResponse(400, "Bad Request", sstp.NewSSTPHeader(req.KeepAlive()), "", sstp.Proto{ Name: "SSTP", Version: "1.4" })
			}
			mimes := make([]string, 0, len(req.Reference) - 1)
			for _, f := range req.Reference[1:] {
				file, err := os.Open(f)
				if err != nil {
					log.Println(err)
					continue
				}
				defer file.Close()
				bytes := make([]byte, 512)
				n, err := file.Read(bytes)
				if err != nil && err != io.EOF {
					log.Println(err)
					continue
				}
				mime := http.DetectContentType(bytes[:n])
				mimes = append(mimes, mime)
			}
			s.SendEvent(structs.Event{
				Method: "GET",
				Option: make(map[string]struct{}),
				Event: "OnFileDrop2",
				Reference: []string{
					strings.Join(req.Reference[1:], "\x01"),
					req.Reference[0],
					strings.Join(mimes, "\x01"),
				},
			})
			for i, m := range mimes {
				switch m {
				case "application/zip":
					s.parent.InstallNar(req.Reference[i + 1], s, false)
				default:
				}
			}
		case "QueryMenuInfo":
			if !s.fromAo(req) {
				return sstp.NewResponse(400, "Bad Request", sstp.NewSSTPHeader(req.KeepAlive()), "", sstp.Proto{ Name: "SSTP", Version: "1.4" })
			}
			if len(req.Reference) == 0 {
				return sstp.NewResponse(400, "Bad Request", sstp.NewSSTPHeader(req.KeepAlive()), "", sstp.Proto{ Name: "SSTP", Version: "1.4" })
			}
			s.openMenu(req.Reference[0])
		case "OpenDefaultMenu":
			if !s.fromAo(req) {
				return sstp.NewResponse(400, "Bad Request", sstp.NewSSTPHeader(req.KeepAlive()), "", sstp.Proto{ Name: "SSTP", Version: "1.4" })
			}
			var items []MenuItem
			err := json.Unmarshal([]byte(req.Reference[0]), &items)
			if err != nil {
				log.Println(err)
				return sstp.NewResponse(400, "Bad Request", sstp.NewSSTPHeader(req.KeepAlive()), "", sstp.Proto{ Name: "SSTP", Version: "1.4" })
			}
			x, err := strconv.Atoi(req.Reference[1])
			if err != nil {
				log.Println(err)
				return sstp.NewResponse(400, "Bad Request", sstp.NewSSTPHeader(req.KeepAlive()), "", sstp.Proto{ Name: "SSTP", Version: "1.4" })
			}
			y, err := strconv.Atoi(req.Reference[2])
			if err != nil {
				log.Println(err)
				return sstp.NewResponse(400, "Bad Request", sstp.NewSSTPHeader(req.KeepAlive()), "", sstp.Proto{ Name: "SSTP", Version: "1.4" })
			}
			s.openDefaultMenu(items, x, y)
		case "OpenScriptInputbox":
			if !s.fromAo(req) {
				return sstp.NewResponse(400, "Bad Request", sstp.NewSSTPHeader(req.KeepAlive()), "", sstp.Proto{ Name: "SSTP", Version: "1.4" })
			}
			s.ai.Request("NOTIFY", "OpenScriptInputBox")
		case "OpenScriptLog":
			if !s.fromAo(req) {
				return sstp.NewResponse(400, "Bad Request", sstp.NewSSTPHeader(req.KeepAlive()), "", sstp.Proto{ Name: "SSTP", Version: "1.4" })
			}
			s.parent.OpenScriptLog()
		case "OpenPreferences":
			if !s.fromAo(req) {
				return sstp.NewResponse(400, "Bad Request", sstp.NewSSTPHeader(req.KeepAlive()), "", sstp.Proto{ Name: "SSTP", Version: "1.4" })
			}
			s.parent.OpenPreferences()
		case "UpdateGhost":
			if !s.fromAo(req) {
				return sstp.NewResponse(400, "Bad Request", sstp.NewSSTPHeader(req.KeepAlive()), "", sstp.Proto{ Name: "SSTP", Version: "1.4" })
			}
			homeurl := ""
			res, err := s.shiori.Request("GET", "homeurl")
			if err != nil {
				log.Println(err)
			} else {
				homeurl = res.Header["Value"]
			}
			if homeurl == "" {
				homeurl = s.shiori.Descript["homeurl"]
			}
			if strings.HasPrefix(homeurl, "http://") || strings.HasPrefix(homeurl, "https://") {
				root, err := os.OpenRoot(s.shiori.Root)
				if err != nil {
					log.Println(err)
				} else {
					s.parent.UpdateGhost(homeurl, root, s, "manual")
				}
			}
		case "ChangeGhost":
			if !s.fromAo(req) {
				return sstp.NewResponse(400, "Bad Request", sstp.NewSSTPHeader(req.KeepAlive()), "", sstp.Proto{ Name: "SSTP", Version: "1.4" })
			}
			if len(req.Reference) == 0 {
				return sstp.NewResponse(400, "Bad Request", sstp.NewSSTPHeader(req.KeepAlive()), "", sstp.Proto{ Name: "SSTP", Version: "1.4" })
			}
			err := s.ChangeGhost(req.Reference[0], true)
			if err != nil {
				log.Println(err)
			}
		case "SummonGhost":
			if !s.fromAo(req) {
				return sstp.NewResponse(400, "Bad Request", sstp.NewSSTPHeader(req.KeepAlive()), "", sstp.Proto{ Name: "SSTP", Version: "1.4" })
			}
			if len(req.Reference) == 0 {
				return sstp.NewResponse(400, "Bad Request", sstp.NewSSTPHeader(req.KeepAlive()), "", sstp.Proto{ Name: "SSTP", Version: "1.4" })
			}
			err := s.parent.StartSakura(req.Reference[0], "call", s)
			if err != nil {
				log.Println(err)
			}
		case "ChangeShell":
			if !s.fromAo(req) {
				return sstp.NewResponse(400, "Bad Request", sstp.NewSSTPHeader(req.KeepAlive()), "", sstp.Proto{ Name: "SSTP", Version: "1.4" })
			}
			if len(req.Reference) == 0 {
				return sstp.NewResponse(400, "Bad Request", sstp.NewSSTPHeader(req.KeepAlive()), "", sstp.Proto{ Name: "SSTP", Version: "1.4" })
			}
			err := s.ChangeShell(req.Reference[0], true)
			if err != nil {
				log.Println(err)
			}
		case "ChangeBalloon":
			if !s.fromAo(req) {
				return sstp.NewResponse(400, "Bad Request", sstp.NewSSTPHeader(req.KeepAlive()), "", sstp.Proto{ Name: "SSTP", Version: "1.4" })
			}
			if len(req.Reference) == 0 {
				return sstp.NewResponse(400, "Bad Request", sstp.NewSSTPHeader(req.KeepAlive()), "", sstp.Proto{ Name: "SSTP", Version: "1.4" })
			}
			err := s.ChangeBalloon(req.Reference[0])
			if err != nil {
				log.Println(err)
			}
		case "ChangeLanguage":
			if !s.fromAo(req) {
				return sstp.NewResponse(400, "Bad Request", sstp.NewSSTPHeader(req.KeepAlive()), "", sstp.Proto{ Name: "SSTP", Version: "1.4" })
			}
			if len(req.Reference) == 0 {
				return sstp.NewResponse(400, "Bad Request", sstp.NewSSTPHeader(req.KeepAlive()), "", sstp.Proto{ Name: "SSTP", Version: "1.4" })
			}
			s.parent.SetPreferences("language", req.Reference[0])
		case "CloseGhost":
			s.SendEvent(structs.Event{
				Method: "GET",
				Option: make(map[string]struct{}),
				Event: "OnClose",
				Reference: []string{ "user" },
			})
		case "CloseAllGhost":
			s.SendEvent(structs.Event{
				Method: "GET",
				Option: make(map[string]struct{}),
				Event: "OnCloseAll",
				Reference: []string{ "user" },
			}, structs.Event{
				Method: "GET",
				Option: make(map[string]struct{}),
				Event: "OnClose",
				Reference: []string{ "user" },
			})
		}
	}
	return sstp.NewResponse(204, "No Content", sstp.NewSSTPHeader(req.KeepAlive()), "", sstp.Proto{ Name: "SSTP", Version: "1.4" })
}

func (s *Sakura) Stop() {
	close(s.quit)
	s.http_cancel.Lock(func(m map[string]context.CancelFunc) {
		for _, v := range m {
			v()
		}
	})
	err := s.shiori.Stop()
	if err != nil {
		log.Println("shiori exited at", err)
	}
	err = s.ao.Stop()
	if err != nil {
		log.Println("ao exited at", err)
	}
	err = s.ai.Stop()
	if err != nil {
		log.Println("ai exited at", err)
	}
}

func (s *Sakura) NotifyInitializationInfo() {
	s.SendEvent(structs.Event{
		Method: "NOTIFY",
		Option: make(map[string]struct{}),
		Event: "OnNotifySelfInfo",
		Reference: []string{
			s.shiori.Descript["name"],
			s.SakuraName(),
			s.KeroName(),
			s.ao.Descript["name"],
			s.ao.Path,
			s.ai.Descript["name"],
			s.ai.Path,
		},
	})
	s.SendEvent(structs.Event{
		Method: "NOTIFY",
		Option: make(map[string]struct{}),
		Event: "OnInitialize",
		Reference: []string{ },
	})
}

func (s *Sakura) MainLoop() {
	go func () {
		defer s.Stop()
		defer s.animation_timer.T.Stop()
		defer s.wait_timer.Stop()
		asts := make([]sakurascript.Ast, 0)
		ch := make(chan struct{}, 100)
		defer close(ch)
		interpret_ticker := time.NewTicker(50 * time.Millisecond)
		defer interpret_ticker.Stop()
		onsecondchange_ticker := time.NewTicker(1 * time.Second)
		defer onsecondchange_ticker.Stop()
		timeout_ch := make(<- chan time.Time)
		restore_ch := make(<- chan time.Time)
		for {
			select {
			case data, ok := <- s.script_ch:
				if ok {
					s.last_script = data.Data
					tmp := sakurascript.Parse(sakurascript.Lex(data.Data))
					if len(tmp) == 0 {
						continue
					}
					ast := tmp[0]
					if ast.Kind == sakurascript.PTag && ast.Str == `\C` {
						for i := 0; i < len(asts); i++ {
							if asts[i].Kind == sakurascript.PTag && asts[i].Str == `\e` {
								asts = asts[:i]
								break
							}
						}
						asts = append(asts, tmp[1:]...)
					} else {
						asts = tmp
						// initialize
						s.quick_section = false
						s.changeSide(0)
						s.ai.Request("NOTIFY", "HideAll")
						s.ai.Request("NOTIFY", "ClearTextAll")
						s.ao.Request("NOTIFY", "OnScriptBegin")
						s.ai.Request("NOTIFY", "OnScriptBegin")
						s.balloon_timeout = kBalloonTimeout
					}
					timeout_ch = make(<- chan time.Time)
					restore_ch = make(<- chan time.Time)
					interpret_ticker.Reset(50 * time.Millisecond)
					ch <- struct{}{}
				} else {
					break
				}
			case <- interpret_ticker.C:
				if !s.paused {
					ch <- struct{}{}
				}
			case <- onsecondchange_ticker.C:
				if len(asts) == 0 {
					s.SendEvent(structs.Event{ Method: "GET", Option: make(map[string]struct{}), Event: "OnSecondChange", Reference: []string{ "", "0", "0", "1" } })
				}
			case <- timeout_ch:
				timeout_ch = make(chan time.Time)
				s.ai.Request("NOTIFY", "HideAll")
				restore_ch = time.After(15 * time.Second)
			case <- restore_ch:
				restore_ch = make(chan time.Time)
				// TODO get surface id
				s.SendEvent(structs.Event{ Method: "GET", Option: make(map[string]struct{}), Event: "OnSurfaceRestore", Reference: []string{} })
			case <- s.wait_timer.C:
				s.paused = false
				interpret_ticker.Reset(50 * time.Millisecond)
				ch <- struct{}{}
			case <- s.animation_timer.T.C:
				res, ok := s.ao.Request("GET", "IsPlayingAnimation", strconv.Itoa(s.side), s.animation_timer.ID)
				if !ok {
					log.Println("Error")
					continue
				}
				if res.Header["Result"] == "0" {
					interpret_ticker.Reset(50 * time.Millisecond)
					s.paused = false
					ch <- struct{}{}
				}
			case <- ch:
				if len(asts) == 0 && !s.alive {
					return
				}
				if len(asts) == 0 || s.paused {
					continue
				}
				for {
					tmp, err := s.interpretScript(asts)
					if err != nil {
						log.Println(err)
					}
					asts = tmp
					if !s.quick_section || s.paused || len(asts) == 0 {
						break
					}
				}
				if len(asts) == 0 {
					s.communicate()
					if s.balloon_timeout > 0 {
						timeout_ch = time.After(time.Duration(s.balloon_timeout) * time.Second)
					}
					s.ao.Request("NOTIFY", "OnScriptEnd")
					s.ai.Request("NOTIFY", "OnScriptEnd")
				}
			}
		}
	}()
	<- s.quit
	s.parent.StopSakura(s.shiori.Key, s.uuid)
}

func (s *Sakura) interpretScript(asts []sakurascript.Ast) ([]sakurascript.Ast, error) {
	index := 0
	in_q := false
	in_a := false
	bind_args := make([]string, 0)
	deferBind := func() {
		if (len(bind_args) > 0) {
			s.ao.Request("NOTIFY", "Bind", bind_args...)
			bind_args = make([]string, 0)
		}
	}
	isBind := func(ast sakurascript.Ast) bool {
		if ast.Kind != sakurascript.PTag {
			return false
		}
		if ast.Str != `\!` {
			return false
		}
		if len(ast.Args) == 0 {
			return false
		}
		switch ast.Args[0] {
		case "bind", "bind-noevent":
			return true
		default:
			return false
		}
	}
	animation_args := make([]string, 0)
	deferAnimation := func() {
		if (len(animation_args) > 0) {
			s.ao.Request("NOTIFY", "InvokeAnimation", animation_args...)
			animation_args = make([]string, 0)
		}
	}
	isAnimation := func(ast sakurascript.Ast) bool {
		if ast.Kind != sakurascript.PTag {
			return false
		}
		if ast.Str == `\i` {
			return true
		}
		if ast.Str != `\!` {
			return false
		}
		if len(ast.Args) == 0 {
			return false
		}
		if ast.Args[0] == "anim" {
			return true
		} else {
			return false
		}
	}
	for {
		if index >= len(asts) {
			deferBind()
			deferAnimation()
			break
		}
		ast := asts[index]
		if !isBind(ast) {
			deferBind()
		}
		if !isAnimation(ast) {
			deferAnimation()
		}
		index++
		switch ast.Kind {
		case sakurascript.PString:
			slice := strings.SplitN(ast.Str, "", 2)
			s.ai.Request("NOTIFY", "AppendText", strconv.Itoa(s.side), slice[0])
			if len(slice) == 2 {
				index--
				ast.Str = slice[1]
				asts[index] = ast
				if !in_q && !in_a {
					return asts[index:], nil
				}
			} else {
				if !in_q && !in_a {
					return asts[index:], nil
				}
			}
		case sakurascript.PTag:
			switch ast.Str {
			case `\-`:
				s.alive = false
				return make([]sakurascript.Ast, 0), nil
			case `\!`:
				if len(ast.Args) == 0 {
					return asts[index:], errors.New(`invalid args size in \!`)
				}
				switch ast.Args[0] {
				case "raise", "notify", "embed":
					if len(ast.Args) < 2 {
						return asts[index:], errors.New(`invalid args size in \![raise/notify]`)
					}
					method := "GET"
					if ast.Args[0] == "notify" {
						method = "NOTIFY"
					}
					opt := make(map[string]struct{})
					if ast.Args[0] == "embed" {
						opt["embed"] = struct{}{}
					}
					s.SendEvent(structs.Event{ Method: method, Option: make(map[string]struct{}), Event: ast.Args[1], Reference: ast.Args[2:] })
				case "timerraise", "timernotify":
					if len(ast.Args) < 4 {
						return asts[index:], errors.New(`invalid args size in \![raise/notify]`)
					}
					method := "GET"
					if ast.Args[0] == "timernotify" {
						method = "NOTIFY"
					}
					limit, err := strconv.Atoi(ast.Args[1])
					if err != nil {
						return asts[index:], err
					}
					loop := false
					if ast.Args[2] == "0" {
						loop = true
					}
					if limit > 0 {
						var fn func()
						var ch <- chan time.Time
						if loop {
							t := time.NewTicker(time.Duration(limit) * time.Millisecond)
							fn = func() {
								t.Stop()
							}
							ch = t.C
						} else {
							t := time.NewTimer(time.Duration(limit) * time.Millisecond)
							fn = func() {
								t.Stop()
							}
							ch = t.C
						}
						s.timer_ch.Lock(func(m map[string]func()) {
							f, ok := m[ast.Args[3]]
							if ok {
								f()
							}
							m[ast.Args[3]] = fn
						})
						go func() {
							for {
								select {
								case <- s.quit:
									return
								case <- ch:
									s.SendEvent(structs.Event{ Method: method, Option: make(map[string]struct{}), Event: ast.Args[3], Reference: ast.Args[4:] })
									if !loop {
										s.timer_ch.Lock(func(m map[string]func()) {
											_, ok := m[ast.Args[3]]
											if ok {
												delete(m, ast.Args[3])
											}
										})
										break
									}
								}
							}
						}()
					} else {
						s.timer_ch.Lock(func(m map[string]func()) {
							f, ok := m[ast.Args[3]]
							if ok {
								f()
								delete(m, ast.Args[3])
							}
						})
					}
				case "raiseother", "notifyother":
					// TODO stub
				case "timerraiseother", "timernotifyother":
					// TODO stub
				case "raiseplugin", "notifyplugin":
					// TODO stub
				case "timerraiseplugin", "timernotifyplugin":
					// TODO stub
				case "bind", "bind-noevent":
					if len(ast.Args) != 4 {
						deferBind()
						return asts[index:], errors.New(`invalid args size in \![bind]`)
					}
					flag := "toggle"
					if ast.Args[3] == "1" {
						flag = "true"
					} else if ast.Args[3] == "0" {
						flag = "false"
					}
					noevent := "false"
					if ast.Str == "bind-noevent" {
						noevent = "true"
					}
					bind_args = append(bind_args, strconv.Itoa(s.side), ast.Args[1], ast.Args[2], "script", flag, noevent)
				case "anim":
					if len(ast.Args) < 3 {
						deferAnimation()
						return asts[index:], errors.New(`invalid args size in \![anim]`)
					}
					switch ast.Args[1] {
					case "clear", "stop", "pause", "resume":
						animation_args = append(animation_args, strconv.Itoa(s.side), ast.Args[2], ast.Args[1], "dummy", "dummy")
					case "offset":
						if len(ast.Args) < 5 {
							deferAnimation()
							return asts[index:], errors.New(`invalid args size in \![anim,offset]`)
						}
						animation_args = append(animation_args, strconv.Itoa(s.side), ast.Args[2], "offset", ast.Args[3], ast.Args[4])
					default:
						deferAnimation()
						return asts[index:], errors.New(`invalid command in \![anim]`)
					}
				case "set":
					// TODO stub
				case "reset":
					// TODO stub
				case "get":
				case "move", "moveasync":
					// TODO stub
				case "execute":
					if len(ast.Args) < 2 {
						return asts[index:], errors.New(`invalid args size in \![execute]`)
					}
					switch ast.Args[1] {
					case "http-get", "http-post", "http-head", "http-put", "http-delete", "http-patch", "http-options":
						log.Println("debug2")
						if len(ast.Args) < 3 {
							return asts[index:], errors.New(`invalid args size in \![execute,http]`)
						}
						method := strings.ToUpper(ast.Args[1][5:])
						url := ast.Args[2]
						opt := structs.HttpOption{
							Accept: "",
							AcceptLanguage: "",
							Authorization: "",
							Cookie: "",
							ContentType: "",
							File: "",
							NoFile: "",
							Headers: [][2]string{},
							Param: []string{},
							ParamCharset: "",
							ParamFile: "",
						}
						id := ""
						is_sync := true
						for _, v := range ast.Args[3:] {
							if strings.HasPrefix(v, "--accept=") {
								opt.Accept = v[9:]
							} else if strings.HasPrefix(v, "--accept-language=") {
								opt.AcceptLanguage = v[18:]
							} else if strings.HasPrefix(v, "--async=") {
								is_sync = false
								id = v[8:]
							} else if strings.HasPrefix(v, "--authorization=") {
								opt.Authorization = v[16:]
							} else if strings.HasPrefix(v, "--cookie=") {
								opt.Cookie = v[9:]
							} else if strings.HasPrefix(v, "--content-type=") {
								opt.ContentType = v[15:]
							} else if strings.HasPrefix(v, "--file=") {
								opt.File = filepath.Clean(v[7:])
							} else if strings.HasPrefix(v, "--header=") {
								kv := strings.SplitN(v[9:], ":", 2)
								if len(kv) == 2 {
									opt.Headers = append(opt.Headers, [2]string{ strings.TrimSpace(kv[0]), strings.TrimSpace(kv[1]) })
								}
							} else if strings.HasPrefix(v, "--insecure=") {
								// TODO stub
							} else if strings.HasPrefix(v, "--nodescript=") {
								// TODO stub
							} else if strings.HasPrefix(v, "--nofile=") {
								opt.NoFile = v[9:]
							} else if strings.HasPrefix(v, "--no-cache=") {
								// TODO stub
							} else if strings.HasPrefix(v, "--param=") {
								opt.Param = append(opt.Param, v[8:])
							} else if strings.HasPrefix(v, "--param-charset=") {
								opt.ParamCharset = v[16:]
							} else if strings.HasPrefix(v, "--param-input-file=") {
								opt.ParamFile = v[19:]
							} else if strings.HasPrefix(v, "--progress-notify=") {
								// TODO stub
							} else if strings.HasPrefix(v, "--streaming") {
								// TODO stub
							} else if strings.HasPrefix(v, "--sync=") {
								is_sync = true
								id = v[7:]
							} else if strings.HasPrefix(v, "--timeout=") {
								// TODO stub
							} else if strings.HasPrefix(v, "--m_websocketProtocol=") {
								// TODO stub
							} else {
								opt.Param = append(opt.Param, strings.Split(v, "&")...)
							}
						}
						ch, cancel, err := s.HttpRequest(method, url, "", opt, s.shiori.Path)
						if err != nil {
							log.Println(err)
							break
						}
						s.http_cancel.Lock(func(m map[string]context.CancelFunc) {
							m[url] = cancel
						})
						f := func() {
							res, ok := <- ch
							s.http_cancel.Lock(func(m map[string]context.CancelFunc) {
								delete(m, url)
							})
							if !ok {
								return
							}
							s.SendEvent(structs.Event{
								Method: "GET",
								Event: "OnExecuteHTTPComplete",
								Reference: []string{
									res.Method,
									id,
									url,
									res.Data,
									res.Status,
									res.Cookie,
									res.Headers,
								},
							})
						}
						if is_sync {
							f()
						} else {
							go func() {
								f()
							}()
						}
					}
				case "send":
					// TODO stub
				case "cancel":
					// TODO stub
				case "*":
					// TODO stub
				case "quicksection":
					// TODO stub
				case "enter":
					// TODO stub
				case "leave":
					// TODO stub
				case "update":
					// TODO stub
				case "updateother":
					// TODO stub
				case "updatebymyself":
					// TODO stub
				case "vanishbymyself":
					// TODO stub
				case "change":
					if len(ast.Args) < 3 {
						return asts[index:], errors.New(`invalid args size in \![change]`)
					}
					switch ast.Args[1] {
					case "ghost":
						raise := false
						if len(ast.Args) >= 3 {
							for _, v := range ast.Args[3:] {
								switch v {
								case "--option=raise-event":
									raise = true
								}
							}
						}
						s.ChangeGhost(ast.Args[2], raise)
					case "shell":
						raise := false
						if len(ast.Args) >= 3 {
							for _, v := range ast.Args[3:] {
								switch v {
								case "--option=raise-event":
									raise = true
								}
							}
						}
						s.ChangeShell(ast.Args[2], raise)
					case "balloon":
						s.ChangeBalloon(ast.Args[2])
					}
				case "call":
					// TODO stub
				case "sound":
					// TODO stub
				case "open":
					// TODO stub
				case "close":
					// TODO stub
				case "reload":
					// TODO stub
				case "load":
					// TODO stub
				case "unload":
					// TODO stub
				default:
				}
			case `\&`:
			case `\*`:
			case `\+`:
			case `\0`, `\h`:
				s.changeSide(0)
			case `\1`, `\u`:
				s.changeSide(1)
			case `\4`:
			case `\5`:
			case `\6`:
			case `\7`:
			case `\8`:
			case `\C`:
				// nop
			case `\a`:
			case `\b`:
				if len(ast.Args) != 1 {
					return asts[index:], errors.New(`invalid args size in \b`)
				}
				n, err := strconv.Atoi(ast.Args[0])
				if err != nil {
					return asts[index:], err
				}
				if n == -1 {
					s.ai.Request("NOTIFY", "Hide", strconv.Itoa(s.side))
				} else if n >= 0 {
					s.ai.Request("NOTIFY", "SetBalloonID", strconv.Itoa(s.side), strconv.Itoa(n))
				}
			case `\c`:
				if len(ast.Args) == 0 {
					s.ai.Request("NOTIFY", "ClearText", strconv.Itoa(s.side))
				} else {
					// TODO stub
				}
			case `\e`, `\z`:
				return make([]sakurascript.Ast, 0), nil
			case `\f`:
				// TODO stub
			case `\i`:
				if len(ast.Args) == 0 {
					deferAnimation()
					return asts[index:], errors.New(`invalid args size in \i`)
				}
				animation_args = append(animation_args, strconv.Itoa(s.side), ast.Args[0], "start", "dummy", "dummy")
				if len(ast.Args) == 2 && ast.Args[1] == "wait" {
					deferAnimation()
					s.paused = true
					s.animation_timer.T.Reset(1 * time.Millisecond)
					s.animation_timer.ID = ast.Args[0]
					return asts[index:], nil
				}
			case `\j`:
				// TODO stub
			case `\m`:
				// TODO stub
			case `\n`:
				switch len(ast.Args) {
				case 0:
					s.ai.Request("NOTIFY", "NewLine", strconv.Itoa(s.side))
					s.ai.Request("NOTIFY", "SetCursorPosition", strconv.Itoa(s.side), "x", "0", "true", "px")
					s.ai.Request("NOTIFY", "SetCursorPosition", strconv.Itoa(s.side), "y", "1", "false", "lh")
				case 1:
					if ast.Args[0] == "half" {
						s.ai.Request("NOTIFY", "NewLine", strconv.Itoa(s.side))
						s.ai.Request("NOTIFY", "SetCursorPosition", strconv.Itoa(s.side), "x", "0", "true", "px")
						s.ai.Request("NOTIFY", "SetCursorPosition", strconv.Itoa(s.side), "y", "0.5", "false", "lh")
					} else {
						// TODO stub
					}
				default:
				}
			case `\p`:
				if len(ast.Args) != 1 {
					return asts[index:], errors.New(`invalid args size in \p`)
				}
				n, err := strconv.Atoi(ast.Args[0])
				if err != nil {
					return asts[index:], err
				}
				s.changeSide(n)
			case `\q`:
				if len(ast.Args) < 2 {
					return asts[index:], errors.New(`invalid args size in \q`)
				}
				side := strconv.Itoa(s.side)
				args := make([]string, 0, 3 + len(ast.Args) - 1)
				args = append(args, side)
				args = append(args, "false")
				args = append(args, ast.Args[1:]...)
				s.ai.Request("NOTIFY", "AppendLinkBegin", args...)
				s.ai.Request("NOTIFY", "AppendText", side, ast.Args[0])
				s.ai.Request("NOTIFY", "AppendLinkEnd", side)
			case `\s`:
				if len(ast.Args) != 1 {
					return asts[index:], errors.New(`invalid args size in \s`)
				}
				if ast.Args[0] == "-1" {
					s.ao.Request("NOTIFY", "Hide", strconv.Itoa(s.side))
				} else {
					s.ao.Request("NOTIFY", "SetSurfaceID", strconv.Itoa(s.side), ast.Args[0])
				}
			case `\t`:
				// TODO stub
			case `\v`:
				// TODO stub
			case `\w`:
				if len(ast.Args) != 1 {
					return asts[index:], errors.New(`invalid args size in \w`)
				}
				n, err := strconv.Atoi(ast.Args[0])
				if err != nil {
					return asts[index:], err
				}
				s.paused = true
				s.wait_timer.Reset(time.Duration(n * 50) * time.Millisecond)
				return asts[index:], nil
			case `\x`:
				// TODO stub
			case `\_!`, `\_?`:
				// parseの段階で処理が終わっているのでnop
			case `\_V`:
				// TODO stub
			case `\_a`:
				// TODO stub
			case `\_b`:
				if len(ast.Args) < 2 {
					return asts[index:], errors.New(`invalid args size \_b`)
				}
				p := ast.Args[0]
				if !filepath.IsAbs(p) {
					p = filepath.Join(s.shiori.Path, p)
				}
				if !strings.HasPrefix(p, path.HomeDir()) {
					log.Println("ninixw", "directory traversal?", p)
				}
				i := 1
				x := "0"
				y := "0"
				inline := "false"
				if ast.Args[i] == "inline" {
					inline = "true"
					i++
				} else {
					if len(ast.Args) < 3 {
						return asts[index:], errors.New(`invalid args size \_b`)
					}
					_, err := strconv.Atoi(ast.Args[i])
					if err != nil {
						return asts[index:], err
					}
					x = ast.Args[i]
					i++
					_, err = strconv.Atoi(ast.Args[i])
					if err != nil {
						return asts[index:], err
					}
					y = ast.Args[i]
					i++
				}
				opaque := "false"
				use_self_alpha := "false"
				clipping := ""
				scaling := ""
				fixed := "false"
				foreground := "false"
				source := ""
				for ; i < len(ast.Args); i++ {
					a := ast.Args[i]
					switch a {
					case "opaque", "--option=opaque":
						opaque = "true"
					case "--option=use_self_alpha":
						use_self_alpha = "true"
					case "--option=fixed":
						fixed = "true"
					case "--option=background":
						foreground = "false"
					case "--option=foreground":
						foreground = "true"
					default:
						if strings.HasPrefix(a, "--clipping=") {
							clipping = a[11:]
						} else if strings.HasPrefix(a, "--scaling=") {
							scaling = a[10:]
						} else if strings.HasPrefix(a, "--source=") {
							source = a[9:]
						}
					}
				}
				s.ai.Request("NOTIFY", "AppendImage", strconv.Itoa(s.side), p, x, y, inline, opaque, use_self_alpha, clipping, scaling, fixed, foreground, source)
			case `\_l`:
				if len(ast.Args) != 2 {
					return asts[index:], errors.New(`invalid args size \_l`)
				}
				if ast.Args[0] == "" && ast.Args[1] == "" {
					continue
				}
				s.ai.Request("NOTIFY", "NewLine", strconv.Itoa(s.side))
				axis := []string{ "x", "y" }
				units := []string{ "px", "em", "lh", "%" }
				for i := 0; i < 2; i++ {
					arg := ast.Args[i]
					if arg == "" {
						continue
					}
					if arg == "center" + axis[i] {
						// TODO stub
					}
					is_absolute := "true"
					if strings.HasPrefix(arg, "@") {
						is_absolute = "false"
						arg = arg[1:]
					}
					unit := "px"
					for _, u := range units {
						if strings.HasSuffix(arg, u) {
							unit = u
							break
						}
					}
					value, err := strconv.ParseFloat(arg, 64)
					if err != nil {
						return asts[index:], err
					}
					if unit == "%" {
						unit = "em"
						value /= 100.0
					}
					s.ai.Request("NOTIFY", "SetCursorPosition", strconv.Itoa(s.side), axis[i], strconv.FormatFloat(value, 'f', -1, 64), is_absolute, unit)
				}
			case `\_m`:
				// TODO stub
			case `\_n`:
				// TODO stub
			case `\_q`:
				s.quick_section = !s.quick_section
			case `\_s`:
				// TODO stub
			case `\_u`:
				// TODO stub
			case `\_v`:
				// TODO stub
			case `\_w`:
				if len(ast.Args) != 1 {
					return asts[index:], errors.New(`invalid args size in \_w`)
				}
				n, err := strconv.Atoi(ast.Args[0])
				if err != nil {
					return asts[index:], err
				}
				s.paused = true
				s.wait_timer.Reset(time.Duration(n) * time.Millisecond)
				return asts[index:], nil
			case `\__c`:
				// TODO stub
			case `\__q`:
				if in_q && len(ast.Args) == 0 {
					s.ai.Request("NOTIFY", "AppendLinkEnd", strconv.Itoa(s.side))
					in_q = false
					return asts[index:], nil
				} else if !in_q && len(ast.Args) > 0 {
					in_q = true
					args := make([]string, 0, 2 + len(ast.Args))
					args = append(args, strconv.Itoa(s.side))
					args = append(args, "false")
					args = append(args, ast.Args...)
					s.ai.Request("NOTIFY", "AppendLinkBegin", args...)
				}
			case `\__t`:
				// TODO stub
			case `\__v`:
				// TODO stub
			case `\__w`:
				// TODO stub
			default:
			}
		case sakurascript.PEnv:
			switch ast.Str {
			default:
			}
		}
	}
	return asts[index:], nil
}

func (s *Sakura) SendEvent(event ...structs.Event) string {
	if len(event) == 0 {
		return ""
	}
	select {
	case <- s.quit:
		return ""
	default:
		// nop
	}
	var e structs.Event
	v := ""
	h := make(map[string]string)
	for _, e = range event {
		res, err := s.shiori.Request(e.Method, e.Event, e.Reference...)
		if err != nil {
			log.Println(err)
			return ""
		}
		h = res.Header
		tmp, ok := res.Header["Value"]
		if ok {
			v = tmp
			break
		}
	}
	if v != "" {
		if _, ok := e.Option["notranslate"]; ok {
			_, ok = e.Option["embed"]
			s.script_ch <- script{ Data: v, Embed: ok }
			s.parent.AppendScriptLog("info", structs.LogData{
				Time: time.Now(),
				Ghost: s.shiori.Descript["name"],
				Status: e.Option,
				Script: v,
			})
		} else {
			res, err := s.shiori.Request("GET", "OnTranslate", v, "", e.Event, strings.Join(e.Reference, "\x01"))
			if err != nil {
				log.Println(err)
			}
			t, ok := res.Header["Value"]
			if ok {
				_, ok = e.Option["embed"]
				s.script_ch <- script{ Data: t, Embed: ok }
				s.parent.AppendScriptLog("info", structs.LogData{
					Time: time.Now(),
					Ghost: s.shiori.Descript["name"],
					Status: e.Option,
					Script: t,
				})
				v = t
			} else {
				_, ok = e.Option["embed"]
				s.script_ch <- script{ Data: v, Embed: ok }
				s.parent.AppendScriptLog("info", structs.LogData{
					Time: time.Now(),
					Ghost: s.shiori.Descript["name"],
					Status: e.Option,
					Script: v,
				})
			}
		}
		s.reserveCommunicate(h, v)
	} else {
		_, ok := e.Option["hideon204"]
		if ok {
			s.ai.Request("NOTIFY", "HideAll")
			s.ai.Request("NOTIFY", "ClearTextAll")
		}
	}
	switch e.Event {
	case "OnCloseAll", "OnClose", "OnGhostChanging":
		s.alive = false
	}
	return v
}

func (s *Sakura) changeSide(side int) {
	if s.side == side {
		return
	}
	s.side = side
	s.ao.Request("NOTIFY", "Create", strconv.Itoa(s.side))
	s.ai.Request("NOTIFY", "Create", strconv.Itoa(s.side))
	s.ao.Request("NOTIFY", "OnScopeChange", strconv.Itoa(s.side))
	s.ai.Request("NOTIFY", "OnScopeChange", strconv.Itoa(s.side))
}

func (s *Sakura) openMenu(from string) {
	n, err := strconv.Atoi(from)
	if err != nil {
		log.Println(err)
		return
	}
	menu := make([]MenuItem, 0)
	side := toSide(n)
	res, err := s.shiori.Request("GET", side + ".recommendsites")
	if err != nil {
		log.Println(err)
		return
	}
	submenu := make([]MenuItem, 0)
	for _, line := range strings.Split(res.Header["Value"], "\x02") {
		slice := strings.Split(line, "\x01")
		if len(slice) < 2 {
			continue
		}
		submenu = append(submenu, MenuItem{
			Type: "item",
			Caption: slice[0],
			Valid: true,
			Command: "VisitSite",
			Args: slice[1:],
		})
	}
	res, err = s.shiori.Request("GET", side + ".recommendbuttoncaption")
	if err != nil {
		log.Println(err)
		return
	}
	caption := s.parent.GetText("おすすめ")
	v, ok := res.Header["Value"]
	if ok {
		caption = v
	}
	menu = append(menu, MenuItem{
		Type: "submenu",
		Caption: caption,
		Valid: true,
		List: submenu,
	})
	res, err = s.shiori.Request("GET", side + ".portalsites")
	if err != nil {
		log.Println(err)
		return
	}
	submenu = make([]MenuItem, 0)
	for _, line := range strings.Split(res.Header["Value"], "\x02") {
		slice := strings.Split(line, "\x01")
		if len(slice) < 2 {
			continue
		}
		submenu = append(submenu, MenuItem{
			Type: "item",
			Caption: slice[0],
			Valid: true,
			Command: "VisitSite",
			Args: slice[1:],
		})
	}
	res, err = s.shiori.Request("GET", side + ".portalbuttoncaption")
	if err != nil {
		log.Println(err)
		return
	}
	caption = s.parent.GetText("ポータルサイト")
	v, ok = res.Header["Value"]
	if ok {
		caption = v
	}
	menu = append(menu, MenuItem{
		Type: "submenu",
		Caption: caption,
		Valid: true,
		List: submenu,
	})
	homeurl := s.shiori.Descript["homeurl"]
	if homeurl == "" {
		res, err := s.shiori.Request("GET", "homeurl")
		if err != nil {
			log.Println(err)
		} else {
			homeurl = res.Header["Value"]
		}
	}
	if !strings.HasPrefix(homeurl, "http://") && strings.HasPrefix(homeurl, "https://") {
		homeurl = ""
	}
	res, err = s.shiori.Request("GET", "updatebuttoncaption")
	if err != nil {
		log.Println(err)
		return
	}
	caption = s.parent.GetText("ネットワーク更新")
	v, ok = res.Header["Value"]
	if ok {
		caption = v
	}
	menu = append(menu, MenuItem{
		Type: "item",
		Caption: caption,
		Valid: homeurl != "",
		Command: "UpdateGhost",
	})
	res, err = s.shiori.Request("GET", "vanishbuttoncaption")
	if err != nil {
		log.Println(err)
		return
	}
	caption = s.parent.GetText("アンインストール")
	v, ok = res.Header["Value"]
	if ok {
		caption = v
	}
	menu = append(menu, MenuItem{
		Type: "item",
		Caption: caption,
		Valid: true,
		Command: "VanishGhost",
	})
	menu = append(menu, MenuItem{
		Type: "submenu",
		Caption: s.parent.GetText("機能"),
		Valid: true,
		List: []MenuItem{
			MenuItem{
				Type: "item",
				Caption: s.parent.GetText("スクリプト入力"),
				Valid: true,
				Command: "OpenScriptInputbox",
			},
			MenuItem{
				Type: "item",
				Caption: s.parent.GetText("スクリプトログ"),
				Valid: true,
				Command: "OpenScriptLog",
			},
		},
	})
	menu = append(menu, MenuItem{
		Type: "submenu",
		Caption: s.parent.GetText("設定"),
		Valid: true,
		List: []MenuItem{
			MenuItem{
				Type: "item",
				Caption: s.parent.GetText("本体設定"),
				Valid: true,
				Command: "OpenPreferences",
			},
		},
	})
	ghosts := s.parent.GetGhosts()
	running := s.parent.GetRunningGhosts()
	l := make([]MenuItem, 0, len(ghosts))
	for _, v := range ghosts {
		_, ok := running[v[1]]
		l = append(l, MenuItem{
			Type: "item",
			Caption: v[0],
			Valid: !ok,
			Command: "ChangeGhost",
			Args: []string{ v[1] },
		})
	}
	menu = append(menu, MenuItem{
		Type: "submenu",
		Caption: s.parent.GetText("ゴースト切り替え"),
		Valid: true,
		List: l,
	})
	l = make([]MenuItem, 0, len(ghosts))
	for _, v := range ghosts {
		_, ok := running[v[1]]
		l = append(l, MenuItem{
			Type: "item",
			Caption: v[0],
			Valid: !ok,
			Command: "SummonGhost",
			Args: []string{ v[1] },
		})
	}
	menu = append(menu, MenuItem{
		Type: "submenu",
		Caption: s.parent.GetText("他のゴーストを呼ぶ"),
		Valid: true,
		List: l,
	})
	shells := make([][]string, 0, len(s.shiori.Shells))
	for k, v := range s.shiori.Shells {
		shells = append(shells, []string{ v.Descript["name"], k})
	}
	slices.SortFunc(shells, func(a []string, b []string) int {
		result := cmp.Compare(a[0], b[0])
		if result == 0 {
			return cmp.Compare(a[1], b[1])
		}
		return result
	})
	l = make([]MenuItem, 0, len(shells))
	for _, v := range shells {
		l = append(l, MenuItem{
			Type: "item",
			Caption: v[0],
			Valid: s.current_shell != v[1],
			Command: "ChangeShell",
			Args: []string{ v[1] },
		})
	}
	menu = append(menu, MenuItem{
		Type: "submenu",
		Caption: s.parent.GetText("シェル"),
		Valid: true,
		List: l,
	})
	menu = append(menu, MenuItem{
		Type: "dressup",
		Caption: s.parent.GetText("着せ替え"),
		Valid: true,
		List: []MenuItem{},
	})
	balloons := s.parent.GetBalloons()
	l = make([]MenuItem, 0, len(balloons))
	for _, v := range balloons {
		l = append(l, MenuItem{
			Type: "item",
			Caption: v[0],
			Valid: s.current_balloon != v[1],
			Command: "ChangeBalloon",
			Args: []string{ v[1] },
		})
	}
	menu = append(menu, MenuItem{
		Type: "submenu",
		Caption: s.parent.GetText("バルーン"),
		Valid: true,
		List: l,
	})
	menu = append(menu, MenuItem{
		Type: "submenu",
		Caption: s.parent.GetText("情報"),
		Valid: true,
		List: []MenuItem{
			MenuItem{
				Type: "item",
				Caption: s.parent.GetText("ベースウェアについて"),
				Valid: true,
				Command: "ShowBasewareVersion",
			},
		},
	})
	current_lang, ok := s.parent.GetPreferences("language")
	if !ok {
		current_lang = "日本語"
	}
	languages := []string{ "日本語", "English" }
	l = make([]MenuItem, 0, len(languages))
	for _, v := range languages {
		l = append(l, MenuItem{
			Type: "item",
			Caption: v,
			Valid: current_lang != v,
			Command: "ChangeLanguage",
			Args: []string{ v },
		})
	}
	menu = append(menu, MenuItem{
		Type: "submenu",
		Caption: s.parent.GetText("Language"),
		Valid: true,
		List: l,
	})
	menu = append(menu, MenuItem{
		Type: "item",
		Caption: s.parent.GetText("終了"),
		Valid: true,
		Command: "CloseGhost",
	})
	menu = append(menu, MenuItem{
		Type: "item",
		Caption: s.parent.GetText("全て終了"),
		Valid: true,
		Command: "CloseAllGhost",
	})
	bytes, err := json.Marshal(menu)
	if err != nil {
		log.Println(err)
		return
	}
	s.ao.Request("NOTIFY", "NotifyMenuInfo", string(bytes), "true")
}

func (s *Sakura) openDefaultMenu(items []MenuItem, x int, y int) {
	if !s.is_menu_opening.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer s.is_menu_opening.Store(false)
		ctx, cancel := context.WithCancel(context.Background())
		cmd := exec.CommandContext(ctx, filepath.Join(path.GuiDir(), "ninixw-contextmenu.exe"), strconv.Itoa(x), strconv.Itoa(y))
		w, err := cmd.StdinPipe()
		if err != nil {
			log.Println(err)
			return
		}
		go func() {
			defer w.Close()
			writer := bufio.NewWriter(w)
			bytes, err := json.Marshal(items)
			if err != nil {
				log.Println(err)
				cancel()
				return
			}
			fmt.Fprintln(writer, string(bytes))
			writer.Flush()
		}()
		r, err := cmd.StdoutPipe()
		if err != nil {
			log.Println(err)
			return
		}
		go func() {
			defer r.Close()
			reader := bufio.NewReader(r)
			bytes, err := utils.ReadLine(reader)
			if err != nil {
				if err != io.EOF {
					log.Println(err)
				}
				return
			}
			go func() {
				var menu MenuItem
				err := json.Unmarshal(bytes, &menu)
				if err != nil {
					log.Println(err)
					return
				}
				conn, err := net.Dial("unix", filepath.Join(path.SockDir(), s.uuid))
				if err != nil {
					log.Println(err)
					return
				}
				defer conn.Close()
				l := make([]string, 0)
				l = append(l, "EXECUTE SSTP/1.4")
				l = append(l, "Charset: UTF-8")
				l = append(l, fmt.Sprintf("Ao: %s", s.uuid_ao))
				l = append(l, fmt.Sprintf("Command: %s", menu.Command))
				for i, v := range menu.Args {
					l = append(l, fmt.Sprintf("Reference%d: %s", i, v))
				}
				l = append(l, "\r\n")
				w := bufio.NewWriter(conn)
				w.WriteString(strings.Join(l, "\r\n"))
				w.Flush()
				_, err = io.ReadAll(conn)
				if err != nil {
					log.Println(err)
					return
				}
				log.Println("click menu end")
			}()
		}()
		err = cmd.Start()
		if err != nil {
			log.Println(err)
			return
		}
		err = cmd.Wait()
		if err != nil {
			log.Println(err)
		}
	}()
}

func (s *Sakura) Uuid() string {
	return s.uuid
}

func (s *Sakura) GhostName() string {
	return s.shiori.Descript["name"]
}

func (s *Sakura) GhostPath() string {
	return s.shiori.Path
}

func (s *Sakura) GhostRoot() string {
	return s.shiori.Root
}

func (s *Sakura) SakuraName() string {
	v, ok := s.shiori.Descript["name.allowoverride"]
	if !ok || v != "0" {
		v, ok = s.ao.Descript["sakura.name"]
		if ok {
			return v
		}
	}
	return s.shiori.Descript["sakura.name"]
}

func (s *Sakura) KeroName() string {
	v, ok := s.shiori.Descript["name.allowoverride"]
	if !ok || v != "0" {
		v, ok = s.ao.Descript["kero.name"]
		if ok {
			return v
		}
	}
	return s.shiori.Descript["kero.name"]
}

func (s *Sakura) LastScript() string {
	return s.last_script
}

func (s *Sakura) ReloadShiori() error {
	s.shiori.Stop()
	sh, err := newShiori(ghost.Ghost{ Key: s.shiori.Key, Path: s.shiori.Path, Descript: s.shiori.Descript })
	if err != nil {
		return err
	}
	s.shiori = sh
	return nil
}

func (s *Sakura) ChangeGhost(g string, raise bool) error {
	if !s.parent.GhostExists(g) {
		return errors.New("ghost not found")
	}
	s.parent.Add()
	defer s.parent.Done()
	if raise {
		s.SendEvent(structs.Event{
			Method: "GET",
			Option: make(map[string]struct{}),
			Event: "OnGhostChanging",
			Reference: []string{ "manual" },
		}, structs.Event{
			Method: "GET",
			Option: make(map[string]struct{}),
			Event: "OnClose",
			Reference: []string{ "user" },
		})
	} else {
		s.alive = false
	}
	<- s.quit
	err := s.parent.StartSakura(g, "change", s)
	if err != nil {
		return err
	}
	return nil
}

func (s *Sakura) ChangeShell(shell string, raise bool) error {
	a, err := newAo(s.shiori.Shells[shell])
	if err != nil {
		return err
	}
	if raise {
		s.SendEvent(structs.Event{
			Method: "GET",
			Option: make(map[string]struct{}),
			Event: "OnShellChanging",
			Reference: []string{ a.Descript["name"], s.ao.Descript["name"], a.Path },
		})
	}
	s.ao.Stop()
	a.Request("NOTIFY", "Initialize", path.AppendDirSeparator(s.ao.Path), "AO")
	a.Request("NOTIFY", "BasewareVersion", "ninixw", version.Version)
	a.Request("NOTIFY", "Endpoint", filepath.Join(path.SockDir(), s.uuid), s.uuid_ao)
	a.Request("NOTIFY", "Create", strconv.Itoa(s.side))
	s.ao = a
	if raise {
		s.SendEvent(structs.Event{
			Method: "GET",
			Option: make(map[string]struct{}),
			Event: "OnShellChanged",
			Reference: []string{ a.Descript["name"], s.shiori.Descript["name"], a.Path },
		})
	}
	return nil
}

func (s *Sakura) ReloadShell() {
	s.ao.Request("NOTIFY", "Reload")
}

func (s *Sakura) ChangeBalloon(b string) error {
	balloon, err := s.parent.GetBalloon(b)
	if err != nil {
		return err
	}
	a, err := newAi(balloon)
	if err != nil {
		return err
	}
	s.ai.Stop()
	a.Request("NOTIFY", "Initialize", path.AppendDirSeparator(a.Path), "AI")
	a.Request("NOTIFY", "BasewareVersion", "ninixw", version.Version)
	a.Request("NOTIFY", "Endpoint", filepath.Join(path.SockDir(), s.uuid), s.uuid_ai)
	a.Request("NOTIFY", "Create", strconv.Itoa(s.side))
	s.ai = a
	return nil
}

func (s *Sakura) ReloadBalloon() {
	s.ai.Request("NOTIFY", "Reload")
}

func (s *Sakura) OnConfigurationChanged() {
	m := make(map[string]string)
	shell_scale, ok := s.parent.GetPreferences("shell_scale")
	if !ok {
		shell_scale = "100"
	}
	m["scale"] = shell_scale
	font_name, ok := s.parent.GetPreferences("font_name")
	if ok {
		m["font"] = font_name
	}
	args := make([]string, 0, len(m))
	for k, v := range m {
		args = append(args, fmt.Sprintf("%s,%s", k, v))
	}
	s.ao.Request("NOTIFY", "ConfigurationChanged", args...)
	s.ai.Request("NOTIFY", "ConfigurationChanged", args...)
}

func (s *Sakura) reserveCommunicate(h map[string]string, script string) {
	name, ok := h["Reference0"]
	if !ok {
		return
	}
	s.communicate_info = make(map[int]string)
	for k, v := range h {
		if !strings.HasPrefix(k, "Reference") {
			continue
		}
		if len(k) == 9 {
			continue
		}
		n, err := strconv.Atoi(v[9:])
		if err != nil {
			continue
		}
		s.communicate_info[n + 1] = v
	}
	s.communicate_info[0] = name
	s.communicate_info[1] = script
}

func (s *Sakura) communicate() {
	if len(s.communicate_info) == 0 {
		return
	}
	name := s.communicate_info[0]
	s.communicate_info[0] = s.SakuraName()
	s.parent.Communicate(name, s.communicate_info)
	s.communicate_info = make(map[int]string)
}
