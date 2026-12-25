package baseware

import (
	"bufio"
	"cmp"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"uuid"

	"ninixw-core/ghost"
	"ninixw-core/interfaces"
	"ninixw-core/log"
	"ninixw-core/path"
	"ninixw-core/sakura"
	"ninixw-core/structs"
	"ninixw-core/utils"
	"ninixw-core/version"
	"ninixw-core/with_mutex"
)

type Baseware struct {
	ghosts with_mutex.WithMutex[string, ghost.Ghost]
	balloons with_mutex.WithMutex[string, ghost.Balloon]
	sakuras with_mutex.WithMutex[string, *sakura.Sakura]
	preferences with_mutex.WithMutex[string, string]
	locales with_mutex.WithMutex[string, map[string]string]
	wg sync.WaitGroup
	wg_gui sync.WaitGroup
	quit chan struct{}
	uuids with_mutex.WithMutex[string, struct{}]
	installs with_mutex.WithMutex[string, struct{}]
	scriptlog_process *scriptlog
	preferences_process *preferences
}

func NewBaseware() *Baseware {
	for _, v := range []string{
		path.GhostDir(),
		path.BalloonDir(),
		path.PluginDir(),
		path.SockDir(),
		path.TmpDir(),
		path.LocaleDir(),
	} {
		err := os.MkdirAll(v, 0755)
		if err != nil {
			panic(err)
		}
	}
	entries, err := os.ReadDir(path.SockDir())
	if err != nil {
		panic(err)
	}
	for _, entry := range entries {
		os.Remove(filepath.Join(path.SockDir(), entry.Name()))
	}

	return &Baseware{
		ghosts: with_mutex.NewWithMutex[string, ghost.Ghost](),
		balloons: with_mutex.NewWithMutex[string, ghost.Balloon](),
		sakuras: with_mutex.NewWithMutex[string, *sakura.Sakura](),
		preferences: with_mutex.NewWithMutex[string, string](),
		locales: with_mutex.NewWithMutex[string, map[string]string](),
		wg: sync.WaitGroup{},
		wg_gui: sync.WaitGroup{},
		quit: make(chan struct{}),
		uuids: with_mutex.NewWithMutex[string, struct{}](),
		installs: with_mutex.NewWithMutex[string, struct{}](),
		scriptlog_process: newScriptlog(),
		preferences_process: newPreferences(),
	}
}

func (b *Baseware) Load() {
	fmt.Println("Loading...")
	entries, err := os.ReadDir(path.LocaleDir())
	if err != nil {
		panic(err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		bytes, err := os.ReadFile(filepath.Join(path.LocaleDir(), entry.Name()))
		if err != nil {
			log.Println(err)
			continue
		}
		var catalog catalog
		err = json.Unmarshal(bytes, &catalog)
		if err != nil {
			log.Println(err)
		}
		b.locales.Lock(func(m map[string]map[string]string) {
			m[catalog.Language] = catalog.Map
		})
	}
	b.loadPreferences()
	ghostDir, err := os.OpenRoot(path.GhostDir())
	if err != nil {
		panic(err)
	}
	dirs := path.Dirs(ghostDir)
	sum := 0
	for _, dir := range dirs {
		g, err := ghost.NewGhost(filepath.Join(path.GhostDir(), dir))
		if err != nil {
			continue
		}
		b.ghosts.Lock(func(m map[string]ghost.Ghost) {
			m[g.Root] = g
		})
		sum++
	}
	fmt.Println(fmt.Sprintf("Loading %d ghosts", sum))
	sum = 0
	balloonDir, err := os.OpenRoot(path.BalloonDir())
	if err != nil {
		panic(err)
	}
	dirs = path.Dirs(balloonDir)
	for _, dir := range dirs {
		balloon, err := ghost.NewBalloon(filepath.Join(path.BalloonDir(), dir))
		if err != nil {
			continue
		}
		b.balloons.Lock(func(m map[string]ghost.Balloon) {
			m[dir] = balloon
		})
		sum++
	}
	fmt.Println(fmt.Sprintf("Loading %d balloons", sum))
}

func (b *Baseware) loadPreferences() {
	file, err := os.Open(filepath.Join(path.HomeDir(), "preferences.txt"))
	if err != nil {
		return
	}
	defer file.Close()

	r := bufio.NewReader(file)
	p := make(map[string]string)
	for {
		bytes, err := utils.ReadLine(r)
		if err != nil {
			break
		}
		line := string(bytes)
		line = strings.TrimRight(line, "\r\n")
		s := strings.SplitN(line, "=", 2)
		if len(s) < 2 {
			continue
		}
		p[strings.TrimSpace(s[0])] = strings.TrimSpace(s[1])
	}
	b.preferences.Lock(func(m map[string]string) {
		for k, v := range p {
			m[k] = v
		}
	})
}

func (b *Baseware) savePreferences() {
	p := make(map[string]string)
	b.preferences.RLock(func(m map[string]string) {
		for k, v := range m {
			p[k] = v
		}
	})
	s := make([]string, 0, len(p))
	for k, v := range p {
		s = append(s, fmt.Sprintf("%s=%s", k, v))
	}
	err := os.WriteFile(filepath.Join(path.HomeDir(), "preferences.txt"), []byte(strings.Join(s, "\r\n")), 0644)
	if err != nil {
		log.Println(err)
	}
}

func (b *Baseware) Run(ghost_name string) {
	i := 1
	b.ghosts.RLock(func(m map[string]ghost.Ghost) {
		i *= len(m)
	})
	b.balloons.RLock(func(m map[string]ghost.Balloon) {
		i *= len(m)
	})
	if i == 0 {
		fmt.Println("")
		fmt.Println("no ghost or no balloon")
		fmt.Println("please run `ninixw --install /path/to/ghost_or_balloon.nar`")
		return
	} else {
		if ghost_name == "" {
			b.preferences.RLock(func(m map[string]string) {
				ghost_name = m["last_ghost"]
			})
			if ghost_name == "" {
				ghost_name = "knowledgeable_kernel"
			}
		}
		b.ghosts.RLock(func(m map[string]ghost.Ghost) {
			_, ok := m[ghost_name]
			if ok {
				return
			}
			ghost_name = filepath.Base(ghost_name)
			for k, v := range m {
				name := filepath.Base(k)
				if ghost_name == name || ghost_name == v.Descript["name"] {
					ghost_name = k
					ok = true
					break
				}
			}
			if ok {
				return
			}
			fmt.Println(fmt.Sprintf("ghost: %s not found", ghost_name))
			for k, v := range m {
				ghost_name = k
				fmt.Println(fmt.Sprintf("call %s instead", v.Descript["name"]))
				break
			}
		})
		err := b.StartSakura(ghost_name, "system", &sakura.Sakura{})
		if err != nil {
			log.Println(err)
		}
	}
	p := filepath.Join(path.SockDir(), "ninix")
	server, err := net.Listen("unix", p)
	if err != nil {
		log.Println(err)
	}
	go func() {
		<- b.quit
		server.Close()
		os.Remove(p)
	}()
	go func() {
		for {
			conn, err := server.Accept()
			if err != nil {
				break
			}
			go func() {
				defer conn.Close()
				r := bufio.NewReader(conn)
				w := bufio.NewWriter(conn)
				for {
					bytes, err := utils.ReadLine(r)
					if err != nil {
						if err != io.EOF {
							log.Println(err)
						}
						break
					}
					line := string(bytes)
					s := strings.SplitN(line, ":", 2)
					command := s[0]
					args := ""
					if len(s) == 2 {
						args = s[1]
					}
					switch command {
					case "GetFMO":
						data := make([]string, 0)
						b.sakuras.RLock(func(m map[string]*sakura.Sakura) {
							for _, v := range m {
								data = append(data, fmt.Sprintf("%s.path\x01%s", v.Uuid(), path.HomeDir()))
								data = append(data, fmt.Sprintf("%s.name\x01%s", v.Uuid(), v.SakuraName()))
								data = append(data, fmt.Sprintf("%s.keroname\x01%s", v.Uuid(), v.KeroName()))
								data = append(data, fmt.Sprintf("%s.ghostpath\x01%s", v.Uuid(), v.GhostRoot()))
								data = append(data, fmt.Sprintf("%s.fullname\x01%s", v.Uuid(), v.GhostName()))
							}
						})
						fmo := fmt.Sprintf("%s\r\n", strings.Join(data, "\r\n"))
						var length uint32 = uint32(len(fmo))
						buf := make([]byte, 4)
						binary.LittleEndian.PutUint32(buf, length)
						w.Write(buf)
						w.WriteString(fmo)
						w.Flush()
					case "CallGhost":
						err := b.StartSakura(args, "system", &sakura.Sakura{})
						if err != nil {
							log.Println(err)
						}
					}
				}
			}()
		}
	}()
	b.wg.Wait()
	close(b.quit)
	b.wg_gui.Wait()
	b.savePreferences()
}

func (b *Baseware) GhostExists(name string) bool {
	var g ghost.Ghost
	ok := false
	b.ghosts.RLock(func(m map[string]ghost.Ghost) {
		g, ok = m[name]
	})
	if !ok {
		b.ghosts.RLock(func(m map[string]ghost.Ghost) {
			for _, v := range m {
				if v.Descript["name"] == name {
					g = v
					ok = true
					break
				}
			}
		})
	}
	if !ok {
		b.ghosts.RLock(func(m map[string]ghost.Ghost) {
			for _, v := range m {
				if filepath.Base(v.Root) == name {
					g = v
					ok = true
					break
				}
			}
		})
	}
	if !ok {
		return false
	}
	s := "master"
	_, ok = g.Shells[s]
	if !ok {
		for k, _ := range g.Shells {
			s = k
			ok = true
			break
		}
	}
	if !ok {
		return false
	}
	b.balloons.RLock(func(m map[string]ghost.Balloon) {
		_, ok = m["balloon_terminal"]
		if ok {
			return
		}
		for _, _ = range m {
			ok = true
			break
		}
	})
	if !ok {
		return false
	}
	return true
}

func (b *Baseware) StartSakura(name string, reason string, from interfaces.ISakuraInfo) error {
	var g ghost.Ghost
	var balloon ghost.Balloon
	ok := false
	b.ghosts.RLock(func(m map[string]ghost.Ghost) {
		g, ok = m[name]
	})
	if !ok {
		b.ghosts.RLock(func(m map[string]ghost.Ghost) {
			for _, v := range m {
				if v.Descript["name"] == name {
					g = v
					ok = true
					break
				}
			}
		})
	}
	if !ok {
		b.ghosts.RLock(func(m map[string]ghost.Ghost) {
			for _, v := range m {
				if filepath.Base(v.Root) == name {
					g = v
					ok = true
					break
				}
			}
		})
	}
	if !ok {
		return errors.New(fmt.Sprintf("ghost: %s not found", name))
	}
	s := "master"
	_, ok = g.Shells[s]
	if !ok {
		for k, _ := range g.Shells {
			s = k
			ok = true
			break
		}
	}
	if !ok {
		return errors.New(fmt.Sprintf("shell not found"))
	}
	balloon_list := make([][]string, 0)
	val, ok := g.Descript["recommend.balloon"]
	if ok {
		balloon_list = append(balloon_list, []string{ "name", val })
	}
	val, ok = g.Descript["recommend.balloon.path"]
	if ok {
		balloon_list = append(balloon_list, []string{ "path", val })
	}
	val, ok = g.Descript["balloon"]
	if ok {
		balloon_list = append(balloon_list, []string{ "name", val })
	}
	val, ok = g.Descript["default.balloon.path"]
	if ok {
		balloon_list = append(balloon_list, []string{ "path", val })
	}
	val, ok = b.GetPreferences("default_balloon")
	if ok {
		balloon_list = append(balloon_list, []string{ "name", val })
	}
	for _, info := range balloon_list {
		switch info[0] {
		case "name":
			b.balloons.RLock(func(m map[string]ghost.Balloon) {
				for _, v := range m {
					if info[1] == v.Descript["name"] {
						balloon = v
						ok = true
						return
					}
				}
			})
		case "path":
			b.balloons.RLock(func(m map[string]ghost.Balloon) {
				for _, v := range m {
					if info[1] == filepath.Base(v.Path) {
						balloon = v
						ok = true
						return
					}
				}
			})
		}
		if ok {
			break
		}
	}
	if !ok {
		b.balloons.RLock(func(m map[string]ghost.Balloon) {
			for _, v := range m {
				balloon = v
				ok = true
				return
			}
		})
	}
	if !ok {
		return errors.New(fmt.Sprintf("balloon not found"))
	}
	u := ""
	b.uuids.Lock(func(m map[string]struct{}) {
		for {
			u = uuid.New().String()
			_, ok := m[u]
			if ok {
				continue
			}
			m[u] = struct{}{}
			break
		}
	})
	instance, err := sakura.NewSakura(b, g, s, balloon, u)
	if err != nil {
		return err
	}
	b.sakuras.Lock(func(m map[string]*sakura.Sakura) {
		m[g.Root] = instance
	})
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		defer func() {
			b.preferences.Lock(func (m map[string]string) {
				m["last_ghost"] = g.Root
			})
		}()
		b.notifyInitializationInfo(instance)
		instance.NotifyInitializationInfo()
		switch reason {
		case "system":
			instance.SendEvent(structs.Event{
				Method: "GET",
				Option: make(map[string]struct{}),
				Event: "OnBoot",
				Reference: []string{ g.Shells[s].Descript["name"] },
			})
		case "change":
			instance.SendEvent(structs.Event{
				Method: "GET",
				Option: make(map[string]struct{}),
				Event: "OnGhostChanged",
				Reference: []string{ from.SakuraName(), from.LastScript(), from.GhostName(), from.GhostPath() },
			}, structs.Event{
				Method: "GET",
				Option: make(map[string]struct{}),
				Event: "OnBoot",
				Reference: []string{ g.Shells[s].Descript["name"] },
			})
		case "call":
			instance.SendEvent(structs.Event{
				Method: "GET",
				Option: make(map[string]struct{}),
				Event: "OnGhostCalled",
				Reference: []string{ from.SakuraName(), from.LastScript(), from.GhostName(), from.GhostPath() },
			}, structs.Event{
				Method: "GET",
				Option: make(map[string]struct{}),
				Event: "OnBoot",
				Reference: []string{ g.Shells[s].Descript["name"] },
			})
		}
		instance.MainLoop()
	}()
	return nil
}

func (b *Baseware) notifyInitializationInfo(s *sakura.Sakura) {
	s.SendEvent(structs.Event{
		Method: "NOTIFY",
		Option: make(map[string]struct{}),
		Event: "basewareversion",
		Reference: []string{ version.Version, "ninixw" },
	})
}

func (b *Baseware) StopSakura(name string, uuid string) {
	b.sakuras.Lock(func(m map[string]*sakura.Sakura) {
		delete(m, name)
	})
	b.uuids.Lock(func(m map[string]struct{}) {
		delete(m, uuid)
	})
}

func (b *Baseware) GetGhosts() [][]string {
	s := make([][]string, 0)
	b.ghosts.Lock(func(m map[string]ghost.Ghost) {
		for k, v := range m {
			s = append(s, []string{ v.Descript["name"], k })
		}
	})
	slices.SortFunc(s, func(a []string, b []string) int {
		result := cmp.Compare(a[0], b[0])
		if result == 0 {
			return cmp.Compare(a[1], b[1])
		}
		return result
	})
	return s
}

func (b *Baseware) GetRunningGhosts() map[string]struct{} {
	running_ghosts := make(map[string]struct{})
	b.sakuras.Lock(func(m map[string]*sakura.Sakura) {
		for k, _ := range m {
			running_ghosts[k] = struct{}{}
		}
	})
	return running_ghosts
}

func (b *Baseware) GetBalloons() [][]string {
	s := make([][]string, 0)
	b.balloons.Lock(func(m map[string]ghost.Balloon) {
		for k, v := range m {
			s = append(s, []string{ v.Descript["name"], k })
		}
	})
	slices.SortFunc(s, func(a []string, b []string) int {
		result := cmp.Compare(a[0], b[0])
		if result == 0 {
			return cmp.Compare(a[1], b[1])
		}
		return result
	})
	return s
}

func (b *Baseware) GetBalloon(balloon string) (ghost.Balloon, error) {
	var ba ghost.Balloon
	var ok bool
	b.balloons.Lock(func(m map[string]ghost.Balloon) {
		ba, ok = m[balloon]
	})
	if !ok {
		return ghost.Balloon{}, errors.New(fmt.Sprintf("balloon not found: %s", balloon))
	}
	return ba, nil
}

func (b *Baseware) GetPreferences(s string) (string, bool) {
	ret := ""
	ok := false
	b.preferences.RLock(func(m map[string]string) {
		ret, ok = m[s]
	})
	return ret, ok
}

func (b *Baseware) SetPreferences(k string, v string) {
	b.preferences.Lock(func(m map[string]string) {
		m[k] = v
	})
}

func (b *Baseware) OpenScriptLog() {
	err := b.scriptlog_process.Exec()
	if err != nil {
		log.Println(err)
	}
}

func (b *Baseware) AppendScriptLog(_ string, data structs.LogData) {
	s := make([]string, 0, len(data.Status))
	for k, _ := range data.Status {
		s = append(s, k)
	}
	slices.SortFunc(s, func(a string, b string) int {
		return cmp.Compare(a, b)
	})
	b.scriptlog_process.Append(fmt.Sprintf("%s\x01%s\x01%s\x01%s", data.Time.Format("2006-01-02 15:04:05"), data.Ghost, strings.Join(s, ","), data.Script))
}

func (b *Baseware) OpenPreferences() {
	err := b.preferences_process.Exec(b)
	if err != nil {
		log.Println(err)
	}
}

func (b *Baseware) NotifyConfigurationChanged() {
	b.sakuras.RLock(func(m map[string]*sakura.Sakura) {
		for _, v := range m {
			v.OnConfigurationChanged()
		}
	})
}

func (b *Baseware) GetText(key string) string {
	ret := key
	lang, ok := b.GetPreferences("language")
	if !ok {
		lang = "日本語"
	}
	b.locales.RLock(func(m map[string]map[string]string) {
		v, ok := m[lang]
		if !ok {
			return
		}
		value, ok := v[key]
		if !ok {
			return
		}
		ret = value
	})
	return ret
}

func (b *Baseware) Add() {
	b.wg.Add(1)
}

func (b *Baseware) Done() {
	b.wg.Done()
}

func (b *Baseware) Communicate(name string, ref map[int]string) {
	var s *sakura.Sakura
	b.sakuras.RLock(func(m map[string]*sakura.Sakura) {
		for _, v := range m {
			if name == v.SakuraName() {
				s = v
			}
		}
	})
	m := -1
	for k, _ := range ref {
		if m < k {
			m = k
		}
	}
	m += 1
	r := make([]string, m)
	for k, v := range ref {
		r[k] = v
	}
	s.SendEvent(structs.Event{
		Method: "GET",
		Option: make(map[string]struct{}),
		Event: "OnCommunicate",
		Reference: r,
	})
}
