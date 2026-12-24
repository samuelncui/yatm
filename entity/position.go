package entity

import (
	"database/sql"
	"database/sql/driver"

	"google.golang.org/protobuf/encoding/protojson"
)

var (
	_ = sql.Scanner(&PositionHealthDetail{})
	_ = driver.Valuer(&PositionHealthDetail{})
)

// protoNames keeps the proto field names, such as mtime_ns, in exported JSON.
var protoNames = protojson.MarshalOptions{UseProtoNames: true}

func (x *PositionHealthDetail) Scan(src any) error { return Scan(x, src) }
func (x *PositionHealthDetail) Value() (driver.Value, error) {
	if x == nil {
		return nil, nil
	}
	return Value(x)
}
func (x *PositionHealthDetail) MarshalJSON() ([]byte, error) { return protoNames.Marshal(x) }
func (x *PositionHealthDetail) UnmarshalJSON(data []byte) error {
	return protojson.Unmarshal(data, x)
}
