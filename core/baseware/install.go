package baseware

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"uuid"

	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/transform"

	"ninixw-core/ghost"
	"ninixw-core/interfaces"
	"ninixw-core/log"
	"ninixw-core/path"
	"ninixw-core/structs"
	"ninixw-core/utils"
)

func (b *Baseware) InstallNar(filename string, s interfaces.IInstallObserver, install_only bool) {
	s.SendEvent(structs.Event{
		Method: "GET",
		Option: make(map[string]struct{}),
		Event: "OnInstallBegin",
		Reference: []string{},
	})
	running := false
	b.installs.Lock(func(m map[string]struct{}) {
		_, ok := m[filename]
		if ok {
			running = true
		} else {
			m[filename] = struct{}{}
		}
	})
	if running {
		s.SendEvent(structs.Event{
			Method: "GET",
			Option: make(map[string]struct{}),
			Event: "OnInstallFailure",
			Reference: []string{ "executing" },
		})
		return
	}
	defer func() {
		b.installs.Lock(func(m map[string]struct{}) {
			delete(m, filename)
		})
	}()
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
	defer func() {
		b.uuids.Lock(func(m map[string]struct{}) {
			delete(m, u)
		})
	}()

	root, err := os.OpenRoot(path.TmpDir())
	if err != nil {
		log.Println(err)
		s.SendEvent(structs.Event{
			Method: "GET",
			Option: make(map[string]struct{}),
			Event: "OnInstallFailure",
			Reference: []string{ "io" },
		})
		return
	}
	defer root.Close()
	err = root.RemoveAll(u)
	if err != nil {
		log.Println(err)
		s.SendEvent(structs.Event{
			Method: "GET",
			Option: make(map[string]struct{}),
			Event: "OnInstallFailure",
			Reference: []string{ "io" },
		})
		return
	}
	err = root.MkdirAll(u, 0755)
	if err != nil {
		log.Println(err)
		s.SendEvent(structs.Event{
			Method: "GET",
			Option: make(map[string]struct{}),
			Event: "OnInstallFailure",
			Reference: []string{ "io" },
		})
		return
	}
	or, err := root.OpenRoot(u)
	if err != nil {
		log.Println(err)
		s.SendEvent(structs.Event{
			Method: "GET",
			Option: make(map[string]struct{}),
			Event: "OnInstallFailure",
			Reference: []string{ "io" },
		})
		return
	}
	defer func() {
		or.Close()
	}()
	r, err := zip.OpenReader(filename)
	if err != nil {
		log.Println(err)
		s.SendEvent(structs.Event{
			Method: "GET",
			Option: make(map[string]struct{}),
			Event: "OnInstallFailure",
			Reference: []string{ "extraction" },
		})
		return
	}
	defer r.Close()
	for _, f := range r.File {
		name := strings.ReplaceAll(f.Name, `\`, "/")
		if f.NonUTF8 {
			name, _, err = transform.String(japanese.ShiftJIS.NewDecoder(), name)
			if err != nil {
				log.Println(err)
				s.SendEvent(structs.Event{
					Method: "GET",
					Option: make(map[string]struct{}),
					Event: "OnInstallFailure",
					Reference: []string{ "charset" },
				})
				return
			}
		}
		if f.Mode() & fs.ModeSymlink != 0 {
			reader, err := f.Open()
			defer reader.Close()
			if err != nil {
				log.Println(err)
				s.SendEvent(structs.Event{
					Method: "GET",
					Option: make(map[string]struct{}),
					Event: "OnInstallFailure",
					Reference: []string{ "io" },
				})
				return
			}
			bytes, err := io.ReadAll(reader)
			if err != nil {
				log.Println(err)
				s.SendEvent(structs.Event{
					Method: "GET",
					Option: make(map[string]struct{}),
					Event: "OnInstallFailure",
					Reference: []string{ "io" },
				})
				return
			}
			sym := string(bytes)
			if !strings.HasPrefix(filepath.Join(root.Name(), sym), root.Name()) {
				log.Println(fmt.Sprintf("ninixw: invalid symlink: %s", sym))
				s.SendEvent(structs.Event{
					Method: "GET",
					Option: make(map[string]struct{}),
					Event: "OnInstallFailure",
					Reference: []string{ "traversal" },
				})
			}
			err = or.MkdirAll(filepath.Dir(name), 0755)
			if err != nil {
				log.Println(err)
				s.SendEvent(structs.Event{
					Method: "GET",
					Option: make(map[string]struct{}),
					Event: "OnInstallFailure",
					Reference: []string{ "mkdir" },
				})
				return
			}
			err = or.Symlink(sym, name)
			if err != nil {
				log.Println(err)
				s.SendEvent(structs.Event{
					Method: "GET",
					Option: make(map[string]struct{}),
					Event: "OnInstallFailure",
					Reference: []string{ "io" },
				})
				return
			}
			continue
		}
		if !filepath.IsLocal(name) {
			log.Println(fmt.Sprintf("ninixw: invalid filename: %s", name))
			s.SendEvent(structs.Event{
				Method: "GET",
				Option: make(map[string]struct{}),
				Event: "OnInstallFailure",
				Reference: []string{ "traversal" },
			})
			return
		}
		reader, err := f.Open()
		if err != nil {
			log.Println(err)
			s.SendEvent(structs.Event{
				Method: "GET",
				Option: make(map[string]struct{}),
				Event: "OnInstallFailure",
				Reference: []string{ "io" },
			})
			return
		}
		defer reader.Close()
		err = or.MkdirAll(filepath.Dir(name), 0755)
		if err != nil {
			log.Println(err)
			s.SendEvent(structs.Event{
				Method: "GET",
				Option: make(map[string]struct{}),
				Event: "OnInstallFailure",
				Reference: []string{ "mkdir" },
			})
			return
		}
		if strings.HasSuffix(name, "/") || strings.HasSuffix(name, `\`) {
			// directory
			continue
		}
		o, err := or.OpenFile(name, os.O_RDWR | os.O_CREATE, 0644)
		if err != nil {
			log.Println(err)
			s.SendEvent(structs.Event{
				Method: "GET",
				Option: make(map[string]struct{}),
				Event: "OnInstallFailure",
				Reference: []string{ "io" },
			})
			return
		}
		defer o.Close()
		_, err = io.Copy(o, reader)
		if err != nil {
			s.SendEvent(structs.Event{
				Method: "GET",
				Option: make(map[string]struct{}),
				Event: "OnInstallFailure",
				Reference: []string{ "io" },
			})
			log.Println(err)
		}
	}
	// うっかりフォルダごとNARにしてしまった場合は1階層掘る
	_, err = or.Stat("install.txt")
	if err != nil {
		dirs := path.Dirs(or)
		if len(dirs) == 1 {
			tmp, err := or.OpenRoot(dirs[0])
			if err != nil {
				s.SendEvent(structs.Event{
					Method: "GET",
					Option: make(map[string]struct{}),
					Event: "OnInstallFailure",
					Reference: []string{ "io" },
				})
				log.Println(err)
				return
			}
			or.Close()
			or = tmp
		}
	}
	id, name, p, err := b.install(or, s, false, install_only)
	if err != nil {
		s.SendEvent(structs.Event{
			Method: "GET",
			Option: make(map[string]struct{}),
			Event: "OnInstallFailure",
			Reference: []string{ err.Error() },
		})
		return
	}
	i := strings.Split(id, "\x01")
	n := strings.Split(name, "\x01")
	ref := []string {
		i[0],
		n[0],
	}
	if len(n) > 1 {
		ref = append(ref, n[1])
	}
	s.SendEvent(structs.Event{
		Method: "GET",
		Option: make(map[string]struct{}),
		Event: "OnInstallCompleteEX",
		Reference: []string{ id, name, p },
	}, structs.Event{
		Method: "GET",
		Option: make(map[string]struct{}),
		Event: "OnInstallComplete",
		Reference: ref,
	})
}

func (b *Baseware) install(root *os.Root, s interfaces.IInstallObserver, in bool, install_only bool) (string, string, string, error) {
	m, err := utils.ReadSetting(root, "install.txt")
	if err != nil {
		log.Println(err)
		s.SendEvent(structs.Event{
			Method: "GET",
			Option: make(map[string]struct{}),
			Event: "OnInstallFailure",
			Reference: []string{ "io" },
		})
		return "", "", "", err
	}
	switch m["type"] {
	case "ghost":
		b_dir := m["balloon.directory"]
		b_src_dir := m["balloon.source.directory"]
		with_balloon := b_dir != "" && b_src_dir != ""
		balloon_dst := ""
		if with_balloon {
			balloon_dst = filepath.Join(path.BalloonDir(), b_dir)
			defer root.RemoveAll(b_src_dir)
			if b.confirm(balloon_dst) {
				os.MkdirAll(balloon_dst, 0755)
				dst, err := os.OpenRoot(balloon_dst)
				if err != nil {
					log.Println(err)
					return "", "", "", err
				}
				defer dst.Close()
				src, err := root.OpenRoot(b_src_dir)
				if err != nil {
					log.Println(err)
					return "", "", "", err
				}
				defer src.Close()
				utils.CopyAll(dst, src)
			} else {
				// TODO cancel
				return "", "", "", errors.New("artificial")
			}
		}
		dir := m["directory"]
		dst := filepath.Join(path.GhostDir(), dir)
		if b.confirm(dst) {
			os.MkdirAll(dst, 0755)
			d, err := os.OpenRoot(dst)
			if err != nil {
				log.Println(err)
				return "", "", "", err
			}
			err = utils.CopyAll(d, root)
			if err != nil {
				log.Println(err)
				return "", "", "", err
			}
			if in {
				break
			}
			if with_balloon {
				g, err := ghost.NewGhost(dst)
				if err != nil {
					return "", "", "", err
				}
				b.ghosts.Lock(func(m map[string]ghost.Ghost) {
					m[g.Root] = g
				})
				if !install_only {
					b.showReadMe(g.Root, g)
				}
				balloon, err := ghost.NewBalloon(balloon_dst)
				if err != nil {
					return "", "", "", err
				}
				b.balloons.Lock(func(m map[string]ghost.Balloon) {
					m[balloon.Path] = balloon
				})
				if !install_only {
					b.showReadMe(balloon.Path, balloon)
				}
				return "ghost\x01balloon", fmt.Sprintf("%s\x01%s", m["name"], balloon.Descript["name"]), fmt.Sprintf("%s\x01%s", dst, balloon_dst), nil
			} else {
				g, err := ghost.NewGhost(dst)
				if err != nil {
					return "", "", "", err
				}
				b.ghosts.Lock(func(m map[string]ghost.Ghost) {
					m[g.Root] = g
				})
				if !install_only {
					b.showReadMe(g.Root, g)
				}
				return "ghost", m["name"], dst, nil
			}
		} else {
			s.SendEvent(structs.Event{
				Method: "GET",
				Option: make(map[string]struct{}),
				Event: "OnInstallFailure",
				Reference: []string{ "artificial" },
			})
			return "", "", "", errors.New("cancel installation")
		}
	case "shell":
		// TODO stub
	case "balloon":
		dir := m["directory"]
		dst := filepath.Join(path.BalloonDir(), dir)
		if b.confirm(dst) {
			os.MkdirAll(dst, 0755)
			d, err := os.OpenRoot(dst)
			if err != nil {
				log.Println(err)
				return "", "", "", err
			}
			err = utils.CopyAll(d, root)
			if err != nil {
				log.Println(err)
				return "", "", "", err
			}
			if in {
				break
			}
			balloon, err := ghost.NewBalloon(dst)
			if err != nil {
				return "", "", "", err
			}
			b.balloons.Lock(func(m map[string]ghost.Balloon) {
				m[balloon.Path] = balloon
			})
			if !install_only {
				b.showReadMe(balloon.Path, balloon)
			}
			s.SendEvent(structs.Event{
				Method: "GET",
				Option: make(map[string]struct{}),
				Event: "OnInstallCompleteEx",
				Reference: []string{ "ghost", m["name"], dst },
			}, structs.Event{
				Method: "GET",
				Option: make(map[string]struct{}),
				Event: "OnInstallComplete",
				Reference: []string{ "ghost", m["name"] },
			})
			return "balloon", m["name"], dst, nil
		} else {
			s.SendEvent(structs.Event{
				Method: "GET",
				Option: make(map[string]struct{}),
				Event: "OnInstallFailure",
				Reference: []string{ "artificial" },
			})
			return "", "", "", errors.New("cancel installation")
		}
	case "supplement":
		// TODO stub
	case "package":
		if in {
			err = errors.New("package in package")
			log.Println(err)
			return "", "", "", err
		}
		// TODO stub
	}
	err = errors.New("invalid type")
	log.Println(err)
	return "", "", "", err
}

func (b *Baseware) confirm(p string) bool {
	_, err := os.Stat(p)
	if errors.Is(err, os.ErrNotExist) {
		return true
	} else if err != nil {
		log.Println(err)
		return false
	}
	cmd := exec.Command(filepath.Join(path.GuiDir(), "ninixw-msgbox.exe"), b.GetText("はい"), b.GetText("いいえ"), b.GetText("上書きしますか？"))
	err = cmd.Run()
	if err != nil {
		return false
	}
	return true
}

func (b *Baseware) showReadMe(root string, info interfaces.IBaseInfo) error {
	readme := "readme.txt"
	if info.Get("readme") != "" {
		readme = info.Get("readme")
	}
	charset := "Shift_JIS"
	if info.Get("readme.charset") != "" {
		charset = info.Get("readme.charset")
	}
	if !filepath.IsLocal(readme) {
		log.Println(fmt.Sprintf("traversal: %s", readme))
		return errors.New("traversal")
	}
	// FIXME LANGを使うべきか、Shift_JIS(CP932)にすべきか。
	_, err := os.Stat(filepath.Join(root, readme))
	if err != nil {
		e, err := os.ReadDir(root)
		if err != nil {
			log.Println(err)
			readme = ""
		}
		found := false
		for _, entry := range e {
			if entry.IsDir() {
				continue
			}
			if strings.ToLower(readme) == strings.ToLower(entry.Name()) {
				found = true
				readme = entry.Name()
				break
			}
		}
		if !found {
			readme = ""
		}
	}
	if readme == "" {
		return errors.New("readme not found")
	}
	bytes, err := os.ReadFile(filepath.Join(root, readme))
	if err == nil {
		b.wg_gui.Add(1)
		go func() {
			defer b.wg_gui.Done()
			ctx, cancel := context.WithCancel(context.Background())
			cmd := exec.CommandContext(ctx, filepath.Join(path.GuiDir(), "ninixw-readme.exe"), charset)
			w, err := cmd.StdinPipe()
			if err != nil {
				log.Println(err)
				return
			}
			go func() {
				defer w.Close()
				w.Write(bytes)
			}()
			err = cmd.Start()
			if err != nil {
				log.Println(err)
				return
			}
			ch := make(chan error)
			go func() {
				ch <- cmd.Wait()
			}()
			select {
			case <- b.quit:
				cancel()
				err := <- ch
				if err != nil {
					log.Println(err)
				}
			case err := <- ch:
				if err != nil {
					log.Println(err)
				}
			}
		}()
	}
	return nil
}
