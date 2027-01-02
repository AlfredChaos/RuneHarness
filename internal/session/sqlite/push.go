// 设备推送 token（#44）：App 经 POST /v1/push/device 注册 Expo Push Token，
// cron/主动唤醒回复落库后由 internal/push 按租户查询发送。写入与读取都
// 显式带 tenant（来自鉴权 token），不经 ctx scope；tenant+token 唯一保证
// 重复注册幂等。
package sqlite

import (
	"context"
	"time"
)

// UpsertPushDevice 注册或刷新设备 token。同一 tenant+token 重复注册只刷新
// platform / updated_at / last_seen，不新增行（幂等）。
func (s *Store) UpsertPushDevice(ctx context.Context, tenant, platform, token string) error {
	if platform == "" {
		platform = "android"
	}
	now := time.Now().UnixMilli()
	_, err := s.db.ExecContext(ctx, `INSERT INTO push_devices
		(tenant_id, platform, token, created_at, updated_at, last_seen)
		VALUES (?,?,?,?,?,?)
		ON CONFLICT(tenant_id, token) DO UPDATE SET
			platform = excluded.platform,
			updated_at = excluded.updated_at,
			last_seen = excluded.last_seen`,
		tenant, platform, token, now, now, now)
	return err
}

// DeletePushDevice 注销设备 token；不存在也返回 nil（幂等）。
func (s *Store) DeletePushDevice(ctx context.Context, tenant, token string) error {
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM push_devices WHERE tenant_id = ? AND token = ?`, tenant, token)
	return err
}

// ListPushTokens 返回该租户已注册的设备 token（最近更新的在前）。
func (s *Store) ListPushTokens(ctx context.Context, tenant string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT token FROM push_devices WHERE tenant_id = ? ORDER BY updated_at DESC`, tenant)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var token string
		if err := rows.Scan(&token); err != nil {
			return nil, err
		}
		out = append(out, token)
	}
	return out, rows.Err()
}
