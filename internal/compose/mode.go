package compose

import "fmt"

type Mode string

const (
	ModeChanged Mode = "changed"
	ModeFull    Mode = "full"
)

func ParseMode(s string) (Mode, error) {
	switch Mode(s) {
	case ModeChanged, ModeFull:
		return Mode(s), nil
	}
	return "", fmt.Errorf("mode %q: want \"changed\" or \"full\"", s)
}
