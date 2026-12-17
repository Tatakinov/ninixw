package ghost

import (
	"errors"
	"os"
	"path/filepath"

	"ninixw-core/path"
	"ninixw-core/utils"
)

type Shell struct {
	baseInfo
}

type Ghost struct {
	baseInfo
	Root string
	Shells map[string]Shell
}

func NewGhost(ghost_path string) (Ghost, error) {
	root, err := os.OpenRoot(ghost_path)
	if err != nil {
		return Ghost{}, err
	}
	defer root.Close()
	file := filepath.Join("ghost", "master", "descript.txt")
	desc, err := utils.ReadSetting(root, file)
	if err != nil {
		return Ghost{}, err
	}
	shells := map[string]Shell{}
	s, err := root.OpenRoot("shell")
	if err != nil {
		return Ghost{}, err
	}
	defer s.Close()
	shell_dirs := path.Dirs(s)
	for _, dir := range shell_dirs {
		desc, err := utils.ReadSetting(s, filepath.Join(dir, "descript.txt"))
		if err != nil {
			continue
		}
		shells[dir] = Shell{ baseInfo: baseInfo {Key: dir, Path: filepath.Join(ghost_path, "shell", dir), Descript: desc } }
	}
	if len(shells) == 0 {
		return Ghost {}, errors.New("no valid shell")
	}
	return Ghost { baseInfo: baseInfo{ Key: filepath.Base(ghost_path), Path: filepath.Join(ghost_path, "ghost", "master"), Descript: desc }, Root: ghost_path, Shells: shells }, nil
}
