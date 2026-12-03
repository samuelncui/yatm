package media

import (
	"github.com/samuelncui/yatm/internal/media/readplan"
)

// ReadOrderMaxItems bounds one planned execution page.
const ReadOrderMaxItems = 1024

// ReadOrderProvider is a read planner provider that can also derive member ranges from saved locators.
type ReadOrderProvider interface {
	readplan.Provider
	Ranges(ReadRequest) ([]readplan.Range, bool)
}
