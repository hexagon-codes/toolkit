package redis

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// FixedWindow 使用服务端时间和绝对毫秒边界。写入结果未明时调用方不得重放扣减。
// 计数客户端必须禁用命令自动重试。可选的标记键用于阻止同一窗口自动重建。
type FixedWindow struct {
	// Key、Marker、Epoch 与 Start/End/Maximum 共同标识窗口与核准配置。
	Key, Marker, Epoch string
	Start, End         time.Time
	Maximum            uint64
}

// WindowState 是固定窗口在一次读取或扣减后的状态。
type WindowState struct {
	Allowed bool
	Used    uint64
	RetryAt time.Time
}

// 固定窗口的操作错误。
var (
	// ErrWindowConflict 表示存量窗口的配置或水位与请求不一致。
	ErrWindowConflict = errors.New("redis: window conflict")
	// ErrWindowContinuity 表示窗口缺失、代次不匹配、标记阻止重建或参数不在有效边界内。
	ErrWindowContinuity = errors.New("redis: unverified window")
	// ErrWindowUnknown 表示 Redis 执行失败，扣减结果未知，不得自动重放。
	ErrWindowUnknown = errors.New("redis: window result unknown")
)

func (w FixedWindow) valid() bool {
	return w.Key != "" && w.Epoch != "" && w.Key != w.Marker && w.Maximum > 0 && w.Maximum <= 1<<53-1 && w.Start.UnixMilli() < w.End.UnixMilli()
}

var restoreFixedWindow = redis.NewScript(`
local t=redis.call('TIME');local now=tonumber(t[1])*1000+math.floor(tonumber(t[2])/1000)
if now<tonumber(ARGV[1]) or now>=tonumber(ARGV[2]) then return -2 end
if redis.call('EXISTS',KEYS[1])==1 then return -1 end
if KEYS[2] then
 if ARGV[7]=='1' and redis.call('EXISTS',KEYS[2])==1 then return -2 end
 redis.call('SET',KEYS[2],ARGV[4],'PXAT',ARGV[2])
end
redis.call('HSET',KEYS[1],'used',ARGV[3],'epoch',ARGV[4],'end',ARGV[2],'maximum',ARGV[5],'basis',ARGV[6])
redis.call('PEXPIREAT',KEYS[1],ARGV[2]);return 1
`)
var readFixedWindow = redis.NewScript(`
local epoch=redis.call('HGET',KEYS[1],'epoch')
if not epoch or epoch~=ARGV[1] then return {-1,0} end
local limit=tonumber(redis.call('HGET',KEYS[1],'maximum'));local last=redis.call('HGET',KEYS[1],'end')
if limit~=tonumber(ARGV[2]) or last~=ARGV[3] then return {-2,0} end
local used=tonumber(redis.call('HGET',KEYS[1],'used'))
if not used then return {-1,0} end
local t=redis.call('TIME');local now=tonumber(t[1])*1000+math.floor(tonumber(t[2])/1000)
if now>=tonumber(last) then return {-1,0} end
if used>=limit then return {0,used} end
if ARGV[4]=='0' then return {1,used} end
used=redis.call('HINCRBY',KEYS[1],'used',1);redis.call('PEXPIREAT',KEYS[1],last);return {1,used}
`)

// Restore 仅凭宿主已核准的水位初始化，不覆盖存量计数和截止时间。
func (w FixedWindow) Restore(ctx context.Context, client redis.Scripter, used uint64, basisRef string, automatic bool) error {
	if !w.valid() || basisRef == "" || used > w.Maximum || client == nil {
		return ErrWindowContinuity
	}
	keys := []string{w.Key}
	if w.Marker != "" {
		keys = append(keys, w.Marker)
	}
	result, e := restoreFixedWindow.Run(ctx, client, keys, w.Start.UnixMilli(), w.End.UnixMilli(), used, w.Epoch, w.Maximum, basisRef, automatic).Int()
	if e != nil {
		return ErrWindowUnknown
	}
	if result == -1 {
		return ErrWindowConflict
	}
	if result != 1 {
		return ErrWindowContinuity
	}
	return nil
}

// Read 在同一个原子操作内检查窗口和代次，consume 为真时仅在有余额时扣一次。
func (w FixedWindow) Read(ctx context.Context, client redis.Scripter, consume bool) (WindowState, error) {
	state := WindowState{RetryAt: w.End}
	if !w.valid() || client == nil {
		return state, ErrWindowContinuity
	}
	mode := "0"
	if consume {
		mode = "1"
	}
	result, e := readFixedWindow.Run(ctx, client, []string{w.Key}, w.Epoch, w.Maximum, w.End.UnixMilli(), mode).Slice()
	if e != nil {
		return state, ErrWindowUnknown
	}
	if len(result) != 2 {
		return state, ErrWindowUnknown
	}
	status, e := strconv.ParseInt(fmt.Sprint(result[0]), 10, 64)
	if e != nil {
		return state, ErrWindowUnknown
	}
	used, e := strconv.ParseUint(fmt.Sprint(result[1]), 10, 64)
	if e != nil {
		return state, ErrWindowUnknown
	}
	if status == -1 {
		return state, ErrWindowContinuity
	}
	if status == -2 {
		return state, ErrWindowConflict
	}
	state.Allowed = status == 1
	state.Used = used
	return state, nil
}
