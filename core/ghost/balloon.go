package ghost

import (
	"os"
	"path/filepath"

	"ninixw-core/utils"
)

type Balloon struct {
	baseInfo
}

func NewBalloon(p string) (Balloon, error) {
	root, err := os.OpenRoot(p)
	if err != nil {
		return Balloon{}, err
	}
	defer root.Close()
	desc, err := utils.ReadSetting(root, "descript.txt")
	if err != nil {
		return Balloon{}, err
	}
	return Balloon{ baseInfo: baseInfo{ Key: filepath.Base(p), Path: p, Descript: desc } }, nil
}
