package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"relicraid/internal/drop"
	"relicraid/internal/raid"

	"github.com/go-sql-driver/mysql"
)

func settleClaimTx(ctx context.Context, tx *sql.Tx, req raid.ClaimRequest) ([]drop.Relic, error) {
	_, err := tx.ExecContext(ctx, "INSERT INTO players (player_id) VALUES (?) ON DUPLICATE KEY UPDATE player_id = player_id", req.PlayerID)
	if err != nil {
		return nil, err
	}
	var pity int
	errQ := tx.QueryRowContext(ctx, "SELECT pity FROM players WHERE player_id = ? FOR UPDATE", req.PlayerID).Scan(&pity)
	if errQ != nil {
		return nil, errQ
	}
	_, errI := tx.ExecContext(ctx, "INSERT INTO claims (run_id,player_id,claimed_at,pity_before) VALUES (?,?,?,?)", req.RunID, req.PlayerID, req.ClaimedAt, pity)
	if errI != nil {
		return nil, errI
	}
	_, errI2 := tx.ExecContext(ctx, "INSERT INTO dungeon_runs (run_id,room_id,seed,rule_version,started_at,finished_at,result) VALUES (?,?,?,?,?,?,?) ON DUPLICATE KEY UPDATE run_id = run_id", req.RunID, req.RoomID, req.Seed[:], drop.RuleVersion, req.StartedAt, req.FinishedAt, "cleared")
	if errI2 != nil {
		return nil, errI2
	}
	var relics []drop.Relic
	for i := 0; i < drop.RelicsPerClaim; i++ {
		relic := drop.Draw(req.Seed, req.PlayerID, drop.RuleVersion, i, pity)
		if relic.Quality == drop.QualityGold {
			pity = 0
		} else {
			pity++
		}
		relics = append(relics, drop.Relic{Quality: relic.Quality, Part: relic.Part})
		_, errIn := tx.ExecContext(ctx, "INSERT INTO relics (player_id,run_id,idx,quality,part) VALUES (?,?,?,?,?)", req.PlayerID, req.RunID, i, drop.QualityName(relic.Quality), drop.PartName(relic.Part))
		if errIn != nil {
			return nil, errIn
		}
	}
	_, errI3 := tx.ExecContext(ctx, "UPDATE players SET pity = ? WHERE player_id = ?", pity, req.PlayerID)
	if errI3 != nil {
		return nil, errI3
	}
	return relics, nil
}
func loadClaimedRelics(ctx context.Context, db *sql.DB, runID int64, playerID int) ([]drop.Relic, error) {

	rows, err := db.QueryContext(ctx, "SELECT quality, part FROM relics WHERE run_id = ? AND player_id = ? ORDER BY idx", runID, playerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	relics := make([]drop.Relic, 0)
	for rows.Next() {
		var quality, part string
		errR := rows.Scan(&quality, &part)
		if errR != nil {
			return nil, errR
		}
		relic := drop.Relic{}
		q, okq := drop.ParseQuality(quality)
		if okq {
			relic.Quality = q
		} else {
			return nil, fmt.Errorf("failed to parse relic quality: %s", quality)
		}
		p, okp := drop.ParsePart(part)
		if okp {
			relic.Part = p
		} else {
			return nil, fmt.Errorf("failed to parse relic part: %s", part)
		}
		relics = append(relics, relic)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if len(relics) != drop.RelicsPerClaim {
		return nil, fmt.Errorf("failed to load claimed relics,run_id:%d player_id:%d, want:%d, fact:%d", runID, playerID, drop.RelicsPerClaim, len(relics))
	}
	return relics, nil
}
func settleOnce(ctx context.Context, db *sql.DB, req raid.ClaimRequest) ([]drop.Relic, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	relics, errSettle := settleClaimTx(ctx, tx, req)
	if errSettle != nil {
		var me *mysql.MySQLError
		if errors.As(errSettle, &me) && me.Number == 1062 {
			tx.Rollback()
			return loadClaimedRelics(ctx, db, req.RunID, req.PlayerID)
		}
		return nil, errSettle
	}
	errCommit := tx.Commit()
	if errCommit != nil {
		return nil, errCommit
	}
	return relics, nil
}
