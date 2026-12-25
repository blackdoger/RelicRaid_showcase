// Package occupancy 管理单个服务进程内的玩家占用。锁内只访问表，不收发消息。
package occupancy

import "sync"

// Registry 的零值可用。每个服务器实例的管理 G 和匹配 G 共享同一个实例。
type Registry struct {
	mu     sync.Mutex
	next   uint64
	owners map[int]uint64
}

// Lease 跟随排队项转交给房间，不随重连更换。旧副本不能释放后来的占用。
type Lease struct {
	registry   *Registry
	player     int
	generation uint64
}

func (r *Registry) Acquire(player int) (Lease, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.owners[player]; ok {
		return Lease{}, false
	}
	if r.owners == nil {
		r.owners = make(map[int]uint64)
	}
	r.next++
	r.owners[player] = r.next
	return Lease{r, player, r.next}, true
}

func (r *Registry) Owns(player int, l Lease) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return l.registry == r && l.player == player && r.owners[player] == l.generation
}

func (l Lease) Release() {
	r := l.registry
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.owners[l.player] == l.generation {
		delete(r.owners, l.player)
	}
}
