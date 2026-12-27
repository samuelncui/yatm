package library

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	querystring "github.com/bytedance/go-querystring-parser"
	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/samuelncui/yatm/internal/usertext"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Live rows expose observed facts rather than falling back to catalog history.
func queryFactColumn(db *gorm.DB, name string) clause.Column {
	if live, _ := db.Get("file_query_live"); live == true {
		return clause.Column{Table: "files", Name: name}
	}
	return fileFactColumn(name)
}

func compileFileQuery(db *gorm.DB, condition querystring.Condition) (clause.Expression, error) {
	// Preserve syntax-tree grouping when translating Boolean nodes and typed predicates.
	switch value := condition.(type) {
	case *querystring.AndCondition:
		left, err := compileFileQuery(db, value.Left)
		if err != nil {
			return nil, err
		}
		right, err := compileFileQuery(db, value.Right)
		if err != nil {
			return nil, err
		}
		return clause.And(left, right), nil
	case *querystring.OrCondition:
		left, err := compileFileQuery(db, value.Left)
		if err != nil {
			return nil, err
		}
		right, err := compileFileQuery(db, value.Right)
		if err != nil {
			return nil, err
		}
		return clause.Or(left, right), nil
	case *querystring.NotCondition:
		expression, err := compileFileQuery(db, value.Condition)
		if err != nil {
			return nil, err
		}
		// GORM's Not flattens AND and negates each child; negate this complete operand instead.
		return clause.Expr{SQL: "NOT (?)", Vars: []any{expression}}, nil
	case *querystring.MatchCondition:
		return compileFileMatch(db, value.Field, value.Value)
	case *querystring.WildcardCondition:
		return compileFileWildcard(db, value.Field, value.Value)
	case *querystring.NumberRangeCondition:
		return compileFileNumberRange(db, value)
	case *querystring.TimeRangeCondition:
		return compileFileTimeRange(db, value)
	case *querystring.RegexpCondition:
		return nil, usertext.With(fmt.Errorf("regular expressions are not supported"), "Search does not support regular expressions. Use the wildcards * and ? instead.")
	default:
		return nil, fmt.Errorf("unsupported query condition %T", condition)
	}
}

func compileFileMatch(db *gorm.DB, field, value string) (clause.Expression, error) {
	// Normalize the field and reject empty operands before typed dispatch.
	field = strings.ToLower(strings.TrimSpace(field))
	if value == "" {
		return nil, usertext.With(fmt.Errorf("query value must not be empty"), "A search condition has no value. Type a value after the field name.")
	}
	// Each typed predicate uses bound values and the authoritative published metadata tables.
	switch field {
	case "":
		return clause.Or(
			containsExpression("files.name", value),
			containsExpression("files.note", value),
			fileTagExpression(db, exactTagExpression(value)),
		), nil
	case "name":
		return containsExpression("files.name", value), nil
	case "note":
		return containsExpression("files.note", value), nil
	case "tag":
		return fileTagExpression(db, exactTagExpression(value)), nil
	case "type":
		return fileTypeExpression(value)
	case "location":
		id, err := strconv.ParseInt(value, 10, 64)
		if err != nil || id <= 0 {
			return nil, usertext.With(fmt.Errorf("location requires a positive Location ID"), "The location condition needs the number of a Location, such as location:1.")
		}
		if live, _ := db.Get("file_query_live"); live == true {
			return clause.Eq{Column: "files.location_id", Value: id}, nil
		}
		query := db.Model(&FileLocation{}).Select("1").Where("file_locations.file_id = files.id AND location_id = ?", id)
		return clause.Expr{SQL: "EXISTS (?)", Vars: []any{query}}, nil
	case "has":
		if live, _ := db.Get("file_query_live"); live == true {
			switch strings.ToLower(value) {
			case "original", "archive", "unknown":
				return clause.Eq{Column: "files.has_" + strings.ToLower(value), Value: true}, nil
			case "duplicates":
				return clause.Expr{SQL: "files.signature IS NOT NULL AND EXISTS (SELECT 1 FROM file_locations duplicate WHERE duplicate.signature = files.signature AND duplicate.file_id <> files.id)"}, nil
			default:
				return nil, usertext.With(fmt.Errorf("has supports original, archive, unknown or duplicates"), "The has condition accepts only original, archive, unknown or duplicates. Use one of these.")
			}
		}
		switch strings.ToLower(value) {
		case "original":
			return clause.Expr{SQL: "EXISTS (?)", Vars: []any{db.Model(&FileLocation{}).Select("1").Where("file_locations.file_id = files.id")}}, nil
		case "archive":
			// The content of the original counts, or the latest saved one of a File without an original, and only in a
			// copy that Restore may read. An unsigned original never falls back to history. A directory on Media has no
			// signature to match.
			health := RestoreCandidateHealth(false)
			original := db.Model(&FileLocation{}).Select("1").Where("file_locations.file_id = files.id")
			current := original.Session(&gorm.Session{}).Joins("JOIN positions ON positions.signature = file_locations.signature").
				Where("positions.health_status IN ?", health)
			saved := db.Model(ModelPosition).Select("1").
				Where("positions.signature = (?) AND positions.health_status IN ?", latestVersionFact("signature"), health)
			return clause.Expr{SQL: "(EXISTS (?) OR NOT EXISTS (?) AND EXISTS (?))", Vars: []any{current, original, saved}}, nil
		case "unknown":
			return clause.Expr{SQL: "EXISTS (?)", Vars: []any{db.Model(&FileLocation{}).Select("1").Where("file_locations.file_id = files.id AND signature IS NULL")}}, nil
		case "duplicates":
			other := db.Table("file_locations AS duplicate").Select("1").
				Where("duplicate.signature = file_locations.signature AND duplicate.file_id <> file_locations.file_id")
			original := db.Model(&FileLocation{}).Select("1").
				Where("file_locations.file_id = files.id AND signature IS NOT NULL").Where("EXISTS (?)", other)
			return clause.Expr{SQL: "EXISTS (?)", Vars: []any{original}}, nil
		default:
			return nil, usertext.With(fmt.Errorf("has supports original, archive, unknown or duplicates"), "The has condition accepts only original, archive, unknown or duplicates. Use one of these.")
		}
	case "size":
		size, err := parseFileSize(value)
		if err != nil {
			return nil, err
		}
		return clause.Eq{Column: queryFactColumn(db, "size"), Value: size}, nil
	case "mtime":
		modified, err := parseFileTime(value)
		if err != nil {
			return nil, err
		}
		return clause.Eq{Column: queryFactColumn(db, "mtime_ns"), Value: modified}, nil
	default:
		return nil, usertext.With(fmt.Errorf("unknown query field %q", field), "Search has no field %q. Use name, tag, note, type, size, mtime, location or has.", field)
	}
}

func compileFileWildcard(db *gorm.DB, field, value string) (clause.Expression, error) {
	field = strings.ToLower(strings.TrimSpace(field))
	if value == "" {
		return nil, fmt.Errorf("query wildcard must not be empty")
	}
	switch field {
	case "":
		return clause.Or(
			wildcardExpression("files.name", value),
			wildcardExpression("files.note", value),
			fileTagExpression(db, wildcardTagExpression(value)),
		), nil
	case "name":
		return wildcardExpression("files.name", value), nil
	case "note":
		return wildcardExpression("files.note", value), nil
	case "tag":
		return fileTagExpression(db, wildcardTagExpression(value)), nil
	case "type", "size", "mtime":
		return nil, usertext.With(fmt.Errorf("query field %q does not support wildcards", field), "The field %q does not accept wildcards. Type an exact value.", field)
	default:
		return nil, usertext.With(fmt.Errorf("unknown query field %q", field), "Search has no field %q. Use name, tag, note, type, size, mtime, location or has.", field)
	}
}

func compileFileNumberRange(db *gorm.DB, value *querystring.NumberRangeCondition) (clause.Expression, error) {
	field := strings.ToLower(strings.TrimSpace(value.Field))
	if field != "size" {
		if exact, ok := exactRangeValue(value.Start, value.End, value.IncludeStart, value.IncludeEnd); ok {
			return compileFileMatch(db, field, exact)
		}
		if field == "" {
			return nil, fmt.Errorf("bare numeric ranges are not supported")
		}
		return nil, usertext.With(fmt.Errorf("query field %q does not support numeric ranges", field), "Only the size field accepts a range of numbers. Change the condition.")
	}
	return fileSizeRangeExpression(db, value)
}

func compileFileTimeRange(db *gorm.DB, value *querystring.TimeRangeCondition) (clause.Expression, error) {
	field := strings.ToLower(strings.TrimSpace(value.Field))
	if field != "mtime" {
		if field == "" {
			return nil, fmt.Errorf("bare time ranges are not supported")
		}
		return nil, usertext.With(fmt.Errorf("query field %q does not support time ranges", field), "Only the mtime field accepts a range of times. Change the condition.")
	}

	// Parse optional bounds and build each comparison explicitly.
	column := queryFactColumn(db, "mtime_ns")
	expressions := make([]clause.Expression, 0, 2)
	if value.Start != nil {
		start, err := parseFileTime(*value.Start)
		if err != nil {
			return nil, err
		}
		if value.IncludeStart {
			expressions = append(expressions, clause.Gte{Column: column, Value: start})
		} else {
			expressions = append(expressions, clause.Gt{Column: column, Value: start})
		}
	}
	if value.End != nil {
		end, err := parseFileTime(*value.End)
		if err != nil {
			return nil, err
		}
		if value.IncludeEnd {
			expressions = append(expressions, clause.Lte{Column: column, Value: end})
		} else {
			expressions = append(expressions, clause.Lt{Column: column, Value: end})
		}
	}
	if len(expressions) == 0 {
		return nil, fmt.Errorf("mtime range requires a bound")
	}
	return clause.And(expressions...), nil
}

func fileSizeRangeExpression(db *gorm.DB, value *querystring.NumberRangeCondition) (clause.Expression, error) {
	// Parse optional bounds and build each comparison explicitly.
	column := queryFactColumn(db, "size")
	expressions := make([]clause.Expression, 0, 2)
	if value.Start != nil {
		start, err := parseFileSize(*value.Start)
		if err != nil {
			return nil, err
		}
		if value.IncludeStart {
			expressions = append(expressions, clause.Gte{Column: column, Value: start})
		} else {
			expressions = append(expressions, clause.Gt{Column: column, Value: start})
		}
	}
	if value.End != nil {
		end, err := parseFileSize(*value.End)
		if err != nil {
			return nil, err
		}
		if value.IncludeEnd {
			expressions = append(expressions, clause.Lte{Column: column, Value: end})
		} else {
			expressions = append(expressions, clause.Lt{Column: column, Value: end})
		}
	}
	if len(expressions) == 0 {
		return nil, fmt.Errorf("size range requires a bound")
	}
	return clause.And(expressions...), nil
}

func containsExpression(column, value string) clause.Expression {
	return resource.Like{Column: column, Pattern: "%" + escapeLike(value, false) + "%"}
}

func wildcardExpression(column, value string) clause.Expression {
	return resource.Like{Column: column, Pattern: escapeLike(value, true)}
}

func exactTagExpression(value string) clause.Expression {
	return clause.Eq{Column: clause.Column{Table: "file_tags", Name: "tag"}, Value: strings.ToLower(strings.TrimSpace(value))}
}

func wildcardTagExpression(value string) clause.Expression {
	return resource.Like{Column: "file_tags.tag", Pattern: escapeLike(strings.ToLower(strings.TrimSpace(value)), true)}
}

func fileTagExpression(db *gorm.DB, condition clause.Expression) clause.Expression {
	subquery := db.Session(&gorm.Session{NewDB: true}).
		Model(ModelFileTag).
		Select("1").
		Where("file_tags.file_id = files.id").
		Where(condition)
	return clause.Expr{SQL: "EXISTS (?)", Vars: []any{subquery}}
}

func fileTypeExpression(value string) (clause.Expression, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "file":
		return clause.Eq{Column: "files.kind", Value: entity.FileKind_FILE_KIND_REGULAR}, nil
	case "dir":
		return clause.Eq{Column: "files.kind", Value: entity.FileKind_FILE_KIND_DIRECTORY}, nil
	default:
		return nil, usertext.With(fmt.Errorf("unexpected File type %q", value), "The type condition accepts only file or dir.")
	}
}

func parseFileSize(value string) (int64, error) {
	size, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0, usertext.With(fmt.Errorf("parse File size %q failed, %w", value, err), "Type the size as a whole number of bytes, such as size:>1048576.")
	}
	if size < 0 {
		return 0, usertext.With(fmt.Errorf("File size must not be negative, size=%d", size), "A size cannot be negative. Type 0 or a larger number.")
	}
	return size, nil
}

func parseFileTime(value string) (int64, error) {
	// Query time bounds share the persisted range and cannot wrap into a different instant.
	modified, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return 0, usertext.With(fmt.Errorf("parse File mtime %q failed, %w", value, err), "Type the time in quotation marks in this form: \"2026-01-01T00:00:00Z\".")
	}
	stamp, err := entity.Nanoseconds(modified)
	if err != nil {
		return 0, usertext.With(fmt.Errorf("parse File mtime %q failed, %w", value, err), "Type the time in quotation marks in this form: \"2026-01-01T00:00:00Z\".")
	}
	return stamp, nil
}

func exactRangeValue(start, end *string, includeStart, includeEnd bool) (string, bool) {
	if start == nil || end == nil {
		return "", false
	}
	if !includeStart || !includeEnd || *start != *end {
		return "", false
	}
	return *start, true
}

func escapeLike(value string, wildcard bool) string {
	var escaped strings.Builder
	escaped.Grow(len(value))
	for _, current := range value {
		switch current {
		case resource.LikeEscape:
			escaped.WriteRune(resource.LikeEscape)
			escaped.WriteRune(resource.LikeEscape)
		case '%', '_':
			escaped.WriteRune(resource.LikeEscape)
			escaped.WriteRune(current)
		case '*':
			if wildcard {
				escaped.WriteByte('%')
				continue
			}
			escaped.WriteRune(current)
		case '?':
			if wildcard {
				escaped.WriteByte('_')
				continue
			}
			escaped.WriteRune(current)
		default:
			escaped.WriteRune(current)
		}
	}
	return escaped.String()
}

// latestVersionFact reads a column of a File's latest saved version. Only code-owned column names reach it.
func latestVersionFact(name string) clause.Expr {
	return clause.Expr{SQL: "SELECT " + name + " FROM file_versions WHERE file_id = files.id ORDER BY " + latestFirst(versionLastArchivedSQL("file_versions")) + " LIMIT 1"}
}

// fileFact is a fact of a File: that of its original, which every original has, or else that of its latest saved
// version. original is the SQL that reads it from the original, or NULL without one.
func fileFact(name, original string) string {
	return fmt.Sprintf("COALESCE(%s, (%s))", original, latestVersionFact(name).SQL)
}

// fileFactColumn is a fileFact as a column that a query over files compares and sorts. Only code-owned column names
// reach it.
func fileFactColumn(name string) clause.Column {
	expression := fileFact(name, "(SELECT "+name+" FROM file_locations WHERE file_id = files.id)")
	switch name {
	case "size":
		expression = fmt.Sprintf("(CASE WHEN files.kind = %d THEN 0 ELSE %s END)", entity.FileKind_FILE_KIND_DIRECTORY, expression)
	case "mtime_ns":
		expression = fmt.Sprintf("(CASE WHEN files.kind = %d THEN files.updated_at_ns ELSE %s END)", entity.FileKind_FILE_KIND_DIRECTORY, expression)
	}
	return clause.Column{Raw: true, Name: expression}
}
