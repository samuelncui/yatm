package calibration

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/samuelncui/yatm/entity"
	"google.golang.org/protobuf/encoding/protojson"
)

// movesFile is the append-only record of a Calibration's measured moves, one protojson line per
// move, in the Job's directory.
const movesFile = "moves.jsonl"

func (r *runner) movesPath(ctx context.Context) (string, error) {
	directory, err := r.exe.EnsureJobWorkPath(ctx, r.job.ID)
	if err != nil {
		return "", err
	}
	return filepath.Join(directory, movesFile), nil
}

// appendMove records one completed move; a crash can leave the last line incomplete.
func appendMove(filename string, move *entity.CalibrationMove) error {
	line, err := protojson.Marshal(move)
	if err != nil {
		return err
	}
	file, err := os.OpenFile(filename, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := file.Write(append(bytes.TrimSpace(line), '\n')); err != nil {
		return fmt.Errorf("write calibration move failed, %w", errClose(file, err))
	}
	return file.Close()
}

func errClose(file *os.File, err error) error {
	if closeErr := file.Close(); closeErr != nil {
		return fmt.Errorf("%w, %v", err, closeErr)
	}
	return err
}

// readMoves reads the recorded moves in order and skips an incomplete last line.
func readMoves(filename string) ([]*entity.CalibrationMove, error) {
	file, err := os.Open(filename)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
	reader := bufio.NewReader(file)
	var moves []*entity.CalibrationMove
	for {
		line, err := reader.ReadBytes('\n')
		complete := err == nil
		if len(bytes.TrimSpace(line)) > 0 && complete {
			move := new(entity.CalibrationMove)
			if protojson.Unmarshal(line, move) != nil {
				return nil, fmt.Errorf("calibration move %d is invalid", len(moves)+1)
			}
			moves = append(moves, move)
		}
		if err != nil {
			// An unterminated last line is a move that was being written when the process stopped.
			return moves, nil
		}
	}
}
