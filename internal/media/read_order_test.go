package media

import "github.com/samuelncui/yatm/entity"

func readOrderPosition(object uint64) *entity.TapeBytePosition {
	return &entity.TapeBytePosition{LogicalObject: object}
}
