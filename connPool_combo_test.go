package vconnpool

// connPool_combo_test.go —— 按“调用序列”组织的组合测试与基准。
//
// go test ./... -run 'TestLifecycleChain|TestKeyAndLimitContracts|TestCheckoutCombinations|TestWaitCombinations|TestConcurrentCloseAndMax|TestClosedAndNilEdges|TestInFlightReadInterrupt|TestMixedStress' -race
// go test ./... -run 'TestBug'        // 只跑缺陷探测
// go test ./... -run 'TestSuspect'    // 只跑依赖 vconn 分类的疑点
// go test ./... -run XXX -bench 'BenchmarkCombinations' -benchmem
//
// 当前实现下会失败的子测试（失败即缺陷，不要改断言去迁就实现）：
//   TestBugNilDialerDropsQuota
//   TestBugDialerErrorDropsConn
//   TestDialInFlightQuota/close_during_dial          （connNum 变负，Num() 掩盖成 0）
//   TestBugPoolOnlyDialCanceledEmpty/canceled
//   TestBugPoolOnlyDialCanceledEmpty/deadline_exceeded
//   TestPutConnSingleRouting/wrong_addr
//   TestPutConnSingleRouting/already_closed
//   TestPutConnSingleRouting/moved_out
//   TestPutConnSingleRouting/cross_pool
//   TestBugUpdateConfigLostUpdate
//   TestBugNegativeIdleTimeout/config
//   TestBugNegativeIdleTimeout/putfull
//   TestBugTypedNilAddr/*（Put / Add 之外的 7 个）
//   TestBugTypedNilAddr/Add_typed_nil_remote
//   TestBugResolveAddrNilResult/nil_nil
//   TestBugResolveAddrNilResult/typed_nil

import (
	"context"
	"errors"
	"io"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// 辅助：Dialer 变体
// ---------------------------------------------------------------------------

type dialFunc func(ctx context.Context, network, address string) (net.Conn, error)

func (f dialFunc) Dial(network, address string) (net.Conn, error) {
	return f(context.Background(), network, address)
}

func (f dialFunc) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	return f(ctx, network, address)
}

var _ Dialer = dialFunc(nil)

// enteredConn 在“用户 Read 真的进到 net.Conn”时把 reading 抬起来，
// 用来避免“构造期的后台读”被误判成用户读。
type enteredConn struct {
	net.Conn
	reading atomic.Int32
}

func (c *enteredConn) Read(b []byte) (int, error) {
	c.reading.Add(1)
	defer c.reading.Add(-1)
	return c.Conn.Read(b)
}

type enteredDialer struct {
	mu    sync.Mutex
	conns []*enteredConn
	peers []net.Conn
}

func (d *enteredDialer) Dial(network, address string) (net.Conn, error) {
	return d.DialContext(context.Background(), network, address)
}

func (d *enteredDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c, s := net.Pipe()
	ec := &enteredConn{Conn: c}
	d.mu.Lock()
	d.conns = append(d.conns, ec)
	d.peers = append(d.peers, s)
	d.mu.Unlock()
	return ec, nil
}

func (d *enteredDialer) last() (*enteredConn, net.Conn) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.conns) == 0 {
		return nil, nil
	}
	return d.conns[len(d.conns)-1], d.peers[len(d.peers)-1]
}

func (d *enteredDialer) closePeers() {
	d.mu.Lock()
	peers := append([]net.Conn(nil), d.peers...)
	d.mu.Unlock()
	for _, p := range peers {
		if p != nil {
			_ = p.Close()
		}
	}
}

// partialTimeout 是 net.Error，Timeout()=true：正是 errDiscard 会放过的那一类。
type partialTimeout struct{}

func (partialTimeout) Error() string   { return "simulated partial write deadline" }
func (partialTimeout) Timeout() bool   { return true }
func (partialTimeout) Temporary() bool { return true }

// partialConn 只在第一次写入时返回“写了 1 字节 + 超时”。
type partialConn struct {
	net.Conn
	mu   sync.Mutex
	done bool
}

func (c *partialConn) Write(b []byte) (int, error) {
	c.mu.Lock()
	if !c.done && len(b) > 1 {
		c.done = true
		c.mu.Unlock()
		return 1, partialTimeout{}
	}
	c.mu.Unlock()
	return c.Conn.Write(b)
}

// preloadConn 在底层连接之前预置一段“用户从未读走”的数据。
type preloadConn struct {
	net.Conn
	mu   sync.Mutex
	data []byte
}

func (c *preloadConn) Read(b []byte) (int, error) {
	c.mu.Lock()
	if len(c.data) > 0 && len(b) > 0 {
		n := copy(b, c.data)
		c.data = c.data[n:]
		c.mu.Unlock()
		return n, nil
	}
	c.mu.Unlock()
	return c.Conn.Read(b)
}

// nilRemoteConn / typedNilRemoteConn 用来探测 Add/Put 对 RemoteAddr 的处理。
type nilRemoteConn struct{ net.Conn }

func (nilRemoteConn) RemoteAddr() net.Addr { return nil }

type typedNilRemoteConn struct{ net.Conn }

func (typedNilRemoteConn) RemoteAddr() net.Addr { return typedNilAddr() }

func typedNilAddr() net.Addr {
	var a *Addr
	return a
}

// ---------------------------------------------------------------------------
// 辅助：判定对端是否真的被关闭（现成的 assertPeerClosed 会把“读超时”当成关闭）
// ---------------------------------------------------------------------------

func peerIsClosed(peer net.Conn) bool {
	if peer == nil {
		return true
	}
	_ = peer.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	var b [1]byte
	_, err := peer.Read(b[:])
	_ = peer.SetReadDeadline(time.Time{})
	if err == nil {
		return false
	}
	if ne, ok := err.(net.Error); ok && ne.Timeout() {
		return false // 没数据可读，但也没关
	}
	return true
}

func assertPeerReallyClosed(t *testing.T, peer net.Conn) {
	t.Helper()
	if !peerIsClosed(peer) {
		t.Fatal("对端没有被关闭：连接泄漏")
	}
}

func waitUntil(t *testing.T, timeout time.Duration, pred func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if pred() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(time.Millisecond)
	}
}

func writeSoon(t *testing.T, peer net.Conn, s string) {
	t.Helper()
	done := make(chan error, 1)
	go func() { _, err := peer.Write([]byte(s)); done <- err }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("peer write: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("对端写入被阻塞：后台读没有启动")
	}
}

// ---------------------------------------------------------------------------
// 缺陷探测：这些用例在当前实现下应当失败
// ---------------------------------------------------------------------------

// Close 与“在途 Dial”交叉：Close 把 connNum 清零，在途 Dial 收尾再减一次。
func TestDialInFlightQuota(t *testing.T) {
	addr := Addr{Net: "tcp", Name: "inflight.quota:1"}

	t.Run("close_during_dial", func(t *testing.T) {
		entered := make(chan struct{})
		release := make(chan struct{})
		peerCh := make(chan net.Conn, 1)
		var once sync.Once
		d := dialFunc(func(ctx context.Context, network, address string) (net.Conn, error) {
			c, s := net.Pipe()
			peerCh <- s
			once.Do(func() { close(entered) })
			<-release
			return c, nil
		})
		p := newTestPool(t, d)
		res := make(chan error, 1)
		go func() {
			c, err := p.Dial(addr.Network(), addr.String())
			if c != nil {
				c.Close()
			}
			res <- err
		}()

		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("dial 没有开始")
		}
		if err := p.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		close(release)
		if err := <-res; err == nil {
			t.Fatal("Close 期间 Dial 返回了可用连接")
		}
		peer := <-peerCh
		t.Cleanup(func() { peer.Close() })
		assertPeerReallyClosed(t, peer)
		if n := p.connNum.Load(); n != 0 {
			t.Fatalf("Close 后 connNum=%d, want 0（Num()=%d 把它掩盖成 0）", n, p.Num())
		}
	})

	t.Run("cancel_during_dial", func(t *testing.T) {
		entered := make(chan struct{})
		var once sync.Once
		d := dialFunc(func(ctx context.Context, network, address string) (net.Conn, error) {
			once.Do(func() { close(entered) })
			<-ctx.Done()
			return nil, ctx.Err()
		})
		p := newTestPool(t, d)
		ctx, cancel := context.WithCancel(context.Background())
		res := make(chan error, 1)
		go func() {
			_, err := p.DialContext(ctx, addr.Network(), addr.String())
			res <- err
		}()
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			cancel()
			t.Fatal("dial 没有开始")
		}
		cancel()
		if err := <-res; !errors.Is(err, context.Canceled) {
			t.Fatalf("DialContext = %v, want context.Canceled", err)
		}
		if n := p.connNum.Load(); n != 0 {
			t.Fatalf("connNum=%d, want 0", n)
		}
	})
}

// 只用池的模式下，空池 + 已取消/已超时 的 ctx 应当先返回 ctx.Err()。
func TestBugPoolOnlyDialCanceledEmpty(t *testing.T) {
	addr := Addr{Net: "tcp", Name: "bug.poolonly:1"}
	var calls atomic.Int32
	d := dialFunc(func(ctx context.Context, network, address string) (net.Conn, error) {
		calls.Add(1)
		c, s := net.Pipe()
		t.Cleanup(func() { s.Close() })
		return c, nil
	})
	p := newTestPool(t, d)

	tests := []struct {
		name string
		mk   func() (context.Context, context.CancelFunc)
		want error
	}{
		{"canceled", func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			return context.WithValue(ctx, PoolConnContextKey, true), func() {}
		}, context.Canceled},
		{"deadline_exceeded", func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			return context.WithValue(ctx, PoolConnContextKey, true), cancel
		}, context.DeadlineExceeded},
	}
	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := tc.mk()
			defer cancel()
			if _, err := p.DialContext(ctx, addr.Network(), addr.String()); !errors.Is(err, tc.want) {
				t.Fatalf("空池 + 已失效 ctx: DialContext = %v, want %v", err, tc.want)
			}
		})
	}

	// 对照：池里有空闲连接时，取消是能正确返回 ctx.Err() 的。
	t.Run("idle_canceled_releases", func(t *testing.T) {
		c := mustDial(t, p, addr)
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		ctx = context.WithValue(ctx, PoolConnContextKey, true)
		if _, err := p.DialContext(ctx, addr.Network(), addr.String()); !errors.Is(err, context.Canceled) {
			t.Fatalf("DialContext = %v, want context.Canceled", err)
		}
		if n := p.Num(); n != 1 {
			t.Fatalf("Num()=%d, want 1", n)
		}
	})

	// 对照：强制新建时取消，不消耗空闲连接。
	t.Run("force_new_canceled_keeps_idle", func(t *testing.T) {
		c := mustDial(t, p, addr)
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		ctx = context.WithValue(ctx, PoolConnContextKey, false)
		if _, err := p.DialContext(ctx, addr.Network(), addr.String()); !errors.Is(err, context.Canceled) {
			t.Fatalf("DialContext = %v, want context.Canceled", err)
		}
		if got := p.NumIdle(addr); got != 1 {
			t.Fatalf("NumIdle()=%d, want 1", got)
		}
	})
}

// Put/PutFull 对 *connSingle 直接 Close()，既不看目标池也不看地址和存活状态。
func TestPutConnSingleRouting(t *testing.T) {
	addr1 := Addr{Net: "tcp", Name: "route.one:1"}
	addr2 := Addr{Net: "tcp", Name: "route.two:1"}

	t.Run("same_pool_same_addr", func(t *testing.T) {
		p := newTestPool(t, newPipeDialer(t))
		c := mustDial(t, p, addr1)
		if err := p.Put(c, addr1); err != nil {
			t.Fatalf("Put = %v", err)
		}
		assertCounts(t, p, addr1, 1, 1, 1)
	})

	t.Run("wrong_addr", func(t *testing.T) {
		p := newTestPool(t, newPipeDialer(t))
		c := mustDial(t, p, addr1)
		if err := p.Put(c, addr2); err != nil {
			t.Fatalf("Put(conn, addr2) != nil，实际addr2->idle=%d , addr1->idle=%d", p.NumIdle(addr2), p.NumIdle(addr1))
		}
		c.Discard()
		c.Close()
		if got := p.Num(); got != 1 {
			t.Fatalf("Num()=%d, want 1", got)
		}
	})

	t.Run("already_closed", func(t *testing.T) {
		p := newTestPool(t, newPipeDialer(t))
		c := mustDial(t, p, addr1)
		c.Discard()
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
		if err := p.Put(c, addr1); err == nil {
			t.Fatal("Put(已关闭的连接) = nil，但连接并没有入池：应返回错误")
		}
		if got := p.Num(); got != 0 {
			t.Fatalf("Num()=%d, want 0", got)
		}
	})

	t.Run("moved_out", func(t *testing.T) {
		p := newTestPool(t, newPipeDialer(t))
		c := mustDial(t, p, addr1)
		raw, err := c.RawConn()
		if err != nil {
			t.Fatal(err)
		}
		if got := p.Num(); got != 0 {
			t.Fatalf("Num()=%d, want 0", got)
		}
		if err := p.Put(c, addr1); err == nil {
			t.Fatalf("Put = %v", err)
		}
		raw.Close()
	})

	t.Run("cross_pool", func(t *testing.T) {
		p1 := newTestPool(t, newPipeDialer(t))
		p2 := newTestPool(t, newPipeDialer(t))
		c := mustDial(t, p1, addr1)
		if err := p2.Put(c, addr1); err == nil {
			t.Fatalf("p2.Put 接受了 p1 的连接：p1 idle=%d p2 idle=%d", p1.NumIdle(addr1), p2.NumIdle(addr1))
		}
		c.Discard()
		c.Close()
		if got := p2.Num(); got != 0 {
			t.Fatalf("p2.Num()=%d, want 0", got)
		}
	})

	// 对照：PutFull 的 timeout 必须覆盖配置里的 IdleTimeout。
	t.Run("putfull_timeout_is_honored", func(t *testing.T) {
		p := newTestPool(t, newPipeDialer(t), func(p *Pool) {
			p.UpdateConfig(func(c *Config) { c.IdleTimeout = time.Hour })
		})
		c := mustDial(t, p, addr1)
		if err := p.PutFull(c, addr1, 20*time.Millisecond, 0); err != nil {
			t.Fatalf("PutFull: %v", err)
		}
		if !waitFor(t, 2*time.Second, func() bool { return p.Num() == 0 && p.NumIdle(addr1) == 0 }) {
			t.Fatalf("PutFull 的自定义超时没生效: Num=%d Idle=%d", p.Num(), p.NumIdle(addr1))
		}
	})
}

// UpdateConfig 是“读快照-改-发布”，并发调用会丢增量。
func TestBugUpdateConfigLostUpdate(t *testing.T) {
	const n = 16
	for round := 0; round < 5; round++ {
		p := New(Config{})
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(n)
		for i := 0; i < n; i++ {
			go func() {
				defer wg.Done()
				<-start
				if err := p.UpdateConfig(func(c *Config) {
					c.MaxConn++
				}); err != nil {
					t.Errorf("UpdateConfig: %v", err)
				}
			}()
		}
		close(start)
		wg.Wait()
		got := p.Config().MaxConn
		_ = p.Close()
		if got != n {
			t.Fatalf("round %d: %d 次并发 UpdateConfig 后 MaxConn=%d, want %d（增量丢失）", round, n, got, n)
		}
	}
}

// 负超时既没被拒绝，也没被当成“立即过期”，而是变成了“永不过期”。
func TestBugNegativeIdleTimeout(t *testing.T) {
	addr := Addr{Net: "tcp", Name: "bug.negtimeout:1"}
	const budget = 300 * time.Millisecond

	t.Run("config", func(t *testing.T) {
		p := newTestPool(t, newPipeDialer(t))
		if err := p.UpdateConfig(func(c *Config) { c.IdleTimeout = -time.Second }); err != nil {
			t.Logf("UpdateConfig 拒绝负超时，视为已修复: %v", err)
			return
		}
		if got := p.Config().IdleTimeout; got >= 0 {
			t.Logf("负超时被归一化为 %v（0 同样是永不过期）", got)
		}
		c := mustDial(t, p, addr)
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
		if !waitFor(t, budget, func() bool { return p.NumIdle(addr) == 0 && p.Num() == 0 }) {
			t.Fatalf("负 IdleTimeout 下空闲连接永不回收: Idle=%d Num=%d", p.NumIdle(addr), p.Num())
		}
	})

	t.Run("putfull", func(t *testing.T) {
		p := newTestPool(t, newPipeDialer(t))
		server, peer := net.Pipe()
		t.Cleanup(func() { peer.Close() })
		if err := p.PutFull(server, addr, -time.Second, 0); err == nil {
			assertPeerReallyClosed(t, peer)
			return
		}
		if !waitFor(t, budget, func() bool { return p.Num() == 0 }) {
			t.Fatalf("PutFull(-1s) 后连接仍留在池里: Idle=%d Num=%d", p.NumIdle(addr), p.Num())
		}
	})
}

// ---------------------------------------------------------------------------
// 疑点：依赖 vconn 对 pipe / 短写 / 预置数据的分类，可能过也可能不过
// ---------------------------------------------------------------------------

func TestSuspectReadTimeoutReuse(t *testing.T) {
	addr := Addr{Net: "tcp", Name: "suspect.timeout:1"}
	pd := newPipeDialer(t)
	p := newTestPool(t, pd)

	c := mustDial(t, p, addr)
	if err := c.SetReadDeadline(time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatal("过期 deadline 的 Read 应报错")
	}
	if err := c.Close(); err != nil {
		t.Fatalf("读超时后 Close: %v", err)
	}
	if p.NumIdle(addr) == 0 {
		t.Fatalf("读超时把连接判死了：errDiscard 认为超时“连接未必坏”，CheckReusable 却又拒绝")
	}
	c2 := mustDial(t, p, addr)
	if !c2.IsReuseConn() {
		t.Fatal("读超时后没有复用连接")
	}
	roundTrip(t, c2, pd.Peer(0), "ok")
	_ = c2.Close()
}

func TestSuspectPartialWrite(t *testing.T) {
	addr := Addr{Net: "tcp", Name: "suspect.partial:1"}
	payload := []byte("0123456789")

	newPool := func(t *testing.T) (*Pool, *pipeDialer, *enteredDialer) {
		t.Helper()
		var peer net.Conn
		d := dialFunc(func(ctx context.Context, network, address string) (net.Conn, error) {
			c, s := net.Pipe()
			peer = s
			go func() { io.Copy(io.Discard, s) }()
			return &partialConn{Conn: c}, nil
		})
		_ = peer
		return newTestPool(t, d), nil, nil
	}

	t.Run("reuse", func(t *testing.T) {
		p, _, _ := newPool(t)
		c := mustDial(t, p, addr)
		n, err := c.Write(payload)
		if err == nil {
			t.Skipf("vconn 吞掉了首次短写: n=%d", n)
		}
		if err := c.Close(); err != nil {
			t.Logf("Close: %v", err)
		}
		if p.NumIdle(addr) == 0 {
			return // 连接已丢弃
		}
		c2 := mustDial(t, p, addr)
		if c2.IsReuseConn() {
			t.Fatalf("只写出 %d/%d 字节的连接被复用：下一个用户会读到残缺流", n, len(payload))
		}
		_ = c2.Close()
	})

	t.Run("raw_after_partial", func(t *testing.T) {
		p, _, _ := newPool(t)
		c := mustDial(t, p, addr)
		n, err := c.Write(payload)
		if err == nil {
			t.Skipf("vconn 吞掉了首次短写: n=%d", n)
		}
		rf, ok := c.(interface {
			RawConnFull() (net.Conn, []byte, error)
		})
		if !ok {
			t.Skip("Conn 没有暴露 RawConnFull")
		}
		raw, pending, rerr := rf.RawConnFull()
		if raw != nil {
			_ = raw.Close()
		}
		if rerr == nil {
			t.Fatalf("部分写之后 RawConnFull 仍交出连接（n=%d, pending=%q）", n, pending)
		}
		_ = c.Close()
	})
}

func TestSuspectUnreadReuse(t *testing.T) {
	addr := Addr{Net: "tcp", Name: "suspect.unread:1"}
	var peer net.Conn
	d := dialFunc(func(ctx context.Context, network, address string) (net.Conn, error) {
		c, s := net.Pipe()
		peer = s
		return &preloadConn{Conn: c, data: []byte("LEAK")}, nil
	})
	t.Cleanup(func() {
		if peer != nil {
			_ = peer.Close()
		}
	})
	p := newTestPool(t, d)

	c := mustDial(t, p, addr)
	if err := c.Close(); err != nil { // 用户一个字节都没读
		t.Fatal(err)
	}
	if p.NumIdle(addr) == 0 {
		return // 有未读数据的连接没有入池
	}
	c2 := mustDial(t, p, addr)
	if !c2.IsReuseConn() {
		return
	}
	defer func() { c2.Close() }()
	if bc, ok := c2.(interface{ Buffered() int }); ok && bc.Buffered() > 0 {
		return // 通过 Buffered 声明了，属于合法语义
	}
	buf := make([]byte, 4)
	if err := c2.SetReadDeadline(time.Now().Add(120 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	n, _ := c2.Read(buf)
	if n > 0 {
		t.Fatalf("复用连接交出了上一个用户没读走的 %q（Buffered()=0，无法预知）", buf[:n])
	}
}

func TestSuspectBackgroundGoroutines(t *testing.T) {
	addr := Addr{Net: "tcp", Name: "suspect.gor:1"}
	p := newTestPool(t, newPipeDialer(t))

	// 预热：让 sweeper 先起来，别把它的 goroutine 算成泄漏
	putIdlePipe(t, p, addr, 0)
	time.Sleep(20 * time.Millisecond)
	runtime.GC()
	base := runtime.NumGoroutine()

	const rounds = 30
	for i := 0; i < rounds; i++ {
		server, peer := net.Pipe()
		if err := p.PutFull(server, addr, time.Minute, 64); err != nil {
			_ = peer.Close()
			t.Fatalf("PutFull: %v", err)
		}
		out, _, err := p.GetFull(addr)
		if err != nil {
			_ = peer.Close()
			t.Fatalf("GetFull: %v", err)
		}
		_ = out.Close()
		_ = peer.Close()
	}

	if !waitUntil(t, 2*time.Second, func() bool {
		runtime.GC()
		return runtime.NumGoroutine() <= base+2
	}) {
		t.Fatalf("每次归还都残留后台读 goroutine: base=%d now=%d", base, runtime.NumGoroutine())
	}
}

// ---------------------------------------------------------------------------
// 组合：应当全部通过
// ---------------------------------------------------------------------------

// 一条覆盖 Dial→PutFull→复用→RawConnFull→跨地址 Put→GetFull→Wait→CloseIdle→再 Dial 的链。
func TestLifecycleChain(t *testing.T) {
	addr := Addr{Net: "tcp", Name: "chain.one:1"}
	addr2 := Addr{Net: "tcp", Name: "chain.two:1"}
	pd := newPipeDialer(t)
	p := newTestPool(t, pd)

	// 1) 新建
	c := mustDial(t, p, addr)
	if c.IsReuseConn() {
		t.Fatal("首次 Dial 不该是复用")
	}
	assertCounts(t, p, addr, 1, 0, 1)

	// 2) 回池，并让后台缓冲抓到 pending
	if err := p.PutFull(c, addr, time.Minute, 4); err != nil {
		t.Fatalf("PutFull: %v", err)
	}
	assertCounts(t, p, addr, 1, 1, 1)
	writeSoon(t, pd.Peer(0), "ping")

	// 3) 只用池的模式取回，必须复用且数据可读
	ctxPool := context.WithValue(context.Background(), PoolConnContextKey, true)
	c2, err := p.DialContext(ctxPool, addr.Network(), addr.String())
	if err != nil {
		t.Fatalf("DialContext: %v", err)
	}
	if !c2.IsReuseConn() {
		t.Fatal("应复用空闲连接")
	}
	if got := pd.Calls(); got != 1 {
		t.Fatalf("dialer calls = %d, want 1", got)
	}
	buf := make([]byte, 4)
	if err := c2.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(c2, buf); err != nil {
		t.Fatalf("read pending: %v", err)
	}
	if string(buf) != "ping" {
		t.Fatalf("pending = %q, want ping", buf)
	}
	if bc, ok := c2.(interface{ Buffered() int }); ok && bc.Buffered() != 0 {
		t.Fatalf("读完 4 字节后 Buffered() = %d, want 0", bc.Buffered())
	}
	_ = c2.SetReadDeadline(time.Time{})

	// 4) 移出底层连接：池计数归零，连接仍可用
	rf, ok := c2.(interface {
		RawConnFull() (net.Conn, []byte, error)
	})
	if !ok {
		t.Fatal("Conn 没有暴露 RawConnFull")
	}
	raw, pending, err := rf.RawConnFull()
	if err != nil {
		t.Fatalf("RawConnFull: %v", err)
	}
	if len(pending) != 0 {
		t.Fatalf("pending = %q, want empty", pending)
	}
	assertCounts(t, p, addr, 0, 0, 0)
	roundTrip(t, raw, pd.Peer(0), "raw-ok")

	// 5) 移出的连接放进另一个地址
	if err := p.Put(raw, addr2); err != nil {
		t.Fatalf("Put(raw, addr2): %v", err)
	}
	assertCounts(t, p, addr2, 1, 1, 1)

	// 6) 从 addr2 取回，链路仍然通
	out, pending2, err := p.GetFull(addr2)
	if err != nil {
		t.Fatalf("GetFull(addr2): %v", err)
	}
	if len(pending2) != 0 {
		t.Fatalf("pending2 = %q", pending2)
	}
	assertCounts(t, p, addr2, 0, 0, 0)
	roundTrip(t, out, pd.Peer(0), "moved")
	_ = out.Close()

	// 7) 空闲等待：先挂起，再被 Put 唤醒
	ch := p.WaitConnIdleGeq(nil, addr, 1)
	select {
	case st := <-ch:
		t.Fatalf("提前满足: %v", st)
	case <-time.After(30 * time.Millisecond):
	}
	c3 := mustDial(t, p, addr)
	if err := c3.Close(); err != nil {
		t.Fatal(err)
	}
	if st := waitStatus(t, ch); st != WaitSatisfied {
		t.Fatalf("status = %v, want WaitSatisfied", st)
	}
	assertCounts(t, p, addr, 1, 1, 1)

	// 8) 关闭该地址的空闲连接，对端必须真的被关
	p.CloseIdleConnection(addr)
	assertCounts(t, p, addr, 0, 0, 0)
	assertPeerReallyClosed(t, pd.Peer(1))

	// 9) 再 Dial 只能新建
	c4 := mustDial(t, p, addr)
	if c4.IsReuseConn() {
		t.Fatal("CloseIdleConnection 之后不该复用")
	}
	if got := pd.Calls(); got != 3 {
		t.Fatalf("dialer calls = %d, want 3", got)
	}
	if err := c4.Close(); err != nil {
		t.Fatal(err)
	}
	assertCounts(t, p, addr, 1, 1, 1)
}

func TestKeyAndLimitContracts(t *testing.T) {
	addr := Addr{Net: "tcp", Name: "limit.main:1"}

	t.Run("network_alias_shares_bucket", func(t *testing.T) {
		cases := [][2]string{
			{"tcp4", "tcp"},
			{"tcp6", "tcp"},
			{"udp4", "udp"},
			{"ip4", "ip"},
		}
		for _, tc := range cases {
			tc := tc
			t.Run(tc[0]+"_"+tc[1], func(t *testing.T) {
				pd := newPipeDialer(t)
				p := newTestPool(t, pd)
				a1 := Addr{Net: tc[0], Name: "alias.test:1"}
				a2 := Addr{Net: tc[1], Name: "alias.test:1"}
				if err := mustDial(t, p, a1).Close(); err != nil {
					t.Fatal(err)
				}
				c2 := mustDial(t, p, a2)
				if !c2.IsReuseConn() {
					t.Fatalf("%s 与 %s 没有共享 bucket", tc[0], tc[1])
				}
				if got := pd.Calls(); got != 1 {
					t.Fatalf("dialer calls = %d, want 1", got)
				}
				_ = c2.Close()
			})
		}
	})

	t.Run("tcp_and_udp_do_not_share", func(t *testing.T) {
		pd := newPipeDialer(t)
		p := newTestPool(t, pd)
		aT := Addr{Net: "tcp", Name: "same.addr:1"}
		aU := Addr{Net: "udp", Name: "same.addr:1"}
		if err := mustDial(t, p, aT).Close(); err != nil {
			t.Fatal(err)
		}
		c2 := mustDial(t, p, aU)
		if c2.IsReuseConn() || pd.Calls() != 2 {
			t.Fatalf("tcp/udp 混用了连接: reuse=%v calls=%d", c2.IsReuseConn(), pd.Calls())
		}
		_ = c2.Close()
	})

	t.Run("maxconn_is_global", func(t *testing.T) {
		pd := newPipeDialer(t)
		p := newTestPool(t, pd, func(p *Pool) {
			p.UpdateConfig(func(c *Config) { c.MaxConn = 1 })
		})
		a1 := Addr{Net: "tcp", Name: "limit.a:1"}
		a2 := Addr{Net: "tcp", Name: "limit.b:1"}
		c := mustDial(t, p, a1)
		if _, err := p.Dial(a2.Network(), a2.String()); !errors.Is(err, ErrConnPoolMax) {
			t.Fatalf("另一个地址不受 MaxConn 约束: %v", err)
		}
		if got := pd.Calls(); got != 1 {
			t.Fatalf("calls = %d, want 1", got)
		}
		_ = c.Close()
	})

	t.Run("idleconn_is_per_addr", func(t *testing.T) {
		p := newTestPool(t, newPipeDialer(t), func(p *Pool) {
			p.UpdateConfig(func(c *Config) { c.IdleConn = 1 })
		})
		a1 := Addr{Net: "tcp", Name: "limit.idle1:1"}
		a2 := Addr{Net: "tcp", Name: "limit.idle2:1"}
		putIdlePipe(t, p, a1, 0)
		putIdlePipe(t, p, a2, 0)
		if got := p.NumIdle(a1); got != 1 {
			t.Fatalf("NumIdle(a1) = %d, want 1", got)
		}
		if got := p.NumIdle(a2); got != 1 {
			t.Fatalf("NumIdle(a2) = %d, want 1（IdleConn 是每地址的）", got)
		}
		if got := p.Num(); got != 2 {
			t.Fatalf("Num() = %d, want 2", got)
		}
	})

	t.Run("idle_limit_keeps_oldest", func(t *testing.T) {
		pd := newPipeDialer(t)
		p := newTestPool(t, pd, func(p *Pool) {
			p.UpdateConfig(func(c *Config) { c.IdleConn = 1 })
		})
		c1 := mustDial(t, p, addr)
		c2 := mustDial(t, p, addr)
		if err := c1.Close(); err != nil {
			t.Fatal(err)
		}
		if err := c2.Close(); err != nil {
			t.Fatalf("超限的 Close 不该返回错误: %v", err)
		}
		assertCounts(t, p, addr, 1, 1, 1)
		assertPeerReallyClosed(t, pd.Peer(1))
		if peerIsClosed(pd.Peer(0)) {
			t.Fatal("淘汰了最旧的空闲连接")
		}
	})

	t.Run("force_new_respects_maxconn", func(t *testing.T) {
		pd := newPipeDialer(t)
		p := newTestPool(t, pd, func(p *Pool) {
			p.UpdateConfig(func(c *Config) { c.MaxConn = 1 })
		})
		if err := mustDial(t, p, addr).Close(); err != nil {
			t.Fatal(err)
		}
		ctxNoPool := context.WithValue(context.Background(), PoolConnContextKey, false)
		if _, err := p.DialContext(ctxNoPool, addr.Network(), addr.String()); !errors.Is(err, ErrConnPoolMax) {
			t.Fatalf("强制新建不检查 MaxConn: %v", err)
		}
		if got := p.NumIdle(addr); got != 1 {
			t.Fatalf("空闲连接被吃掉了: %d", got)
		}
		if got := pd.Calls(); got != 1 {
			t.Fatalf("calls = %d, want 1", got)
		}
	})
}

func TestCheckoutCombinations(t *testing.T) {
	addr := Addr{Net: "tcp", Name: "checkout.combo:1"}

	t.Run("get_does_not_touch_in_use", func(t *testing.T) {
		p := newTestPool(t, newPipeDialer(t))
		c := mustDial(t, p, addr)
		if _, _, err := p.GetFull(addr); !errors.Is(err, ErrConnNotAvailable) {
			t.Fatalf("在用连接被当成空闲取走了: %v", err)
		}
		_ = c.Close()
		assertCounts(t, p, addr, 1, 1, 1)
	})

	t.Run("single_idle_single_winner", func(t *testing.T) {
		p := newTestPool(t, newPipeDialer(t))
		_, peer := putIdlePipe(t, p, addr, 0)
		var wins atomic.Int32
		var mu sync.Mutex
		var winner net.Conn
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				conn, _, err := p.GetFull(addr)
				if err != nil {
					if !errors.Is(err, ErrConnNotAvailable) {
						t.Errorf("GetFull: %v", err)
					}
					return
				}
				wins.Add(1)
				mu.Lock()
				if winner == nil {
					winner = conn
				} else {
					_ = conn.Close()
				}
				mu.Unlock()
			}()
		}
		wg.Wait()
		if got := wins.Load(); got != 1 {
			t.Fatalf("同一个空闲连接被取走 %d 次", got)
		}
		assertCounts(t, p, addr, 0, 0, 0)
		mu.Lock()
		w := winner
		mu.Unlock()
		if w == nil {
			t.Fatal("没有赢家")
		}
		roundTrip(t, w, peer, "win")
		_ = w.Close()
	})

	t.Run("get_transfers_ownership", func(t *testing.T) {
		p := newTestPool(t, newPipeDialer(t))
		putIdlePipe(t, p, addr, 0)
		conn, _, err := p.GetFull(addr)
		if err != nil {
			t.Fatal(err)
		}
		assertCounts(t, p, addr, 0, 0, 0)
		_ = conn.Close()
		assertCounts(t, p, addr, 0, 0, 0) // Get 出来的连接关掉不能回到池里
		if _, _, err := p.GetFull(addr); !errors.Is(err, ErrConnNotAvailable) {
			t.Fatalf("GetFull = %v, want ErrConnNotAvailable", err)
		}
	})

	t.Run("get_then_put_restores_count", func(t *testing.T) {
		p := newTestPool(t, newPipeDialer(t))
		_, peer := putIdlePipe(t, p, addr, 0)
		conn, err := p.Get(addr)
		if err != nil {
			t.Fatal(err)
		}
		if got := p.Num(); got != 0 {
			t.Fatalf("Get 后 Num()=%d, want 0", got)
		}
		if err := p.Put(conn, addr); err != nil {
			t.Fatalf("Put(Get 出来的连接): %v", err)
		}
		assertCounts(t, p, addr, 1, 1, 1)
		out, _, err := p.GetFull(addr)
		if err != nil {
			t.Fatal(err)
		}
		roundTrip(t, out, peer, "back")
		_ = out.Close()
	})

	t.Run("get_full1_releases_quota", func(t *testing.T) {
		p := newTestPool(t, newPipeDialer(t), func(p *Pool) {
			p.UpdateConfig(func(c *Config) { c.MaxConn = 1 })
		})
		_, peer := putIdlePipe(t, p, addr, 0)
		conn, _, err := p.GetFull1(addr)
		if err != nil {
			t.Fatal(err)
		}
		if got := p.Num(); got != 0 {
			t.Fatalf("GetFull1 后 Num()=%d, want 0", got)
		}
		roundTrip(t, conn, peer, "g1")
		_ = conn.Close()
		c, err := p.Dial(addr.Network(), addr.String())
		if err != nil {
			t.Fatalf("配额没释放，Dial: %v", err)
		}
		_ = c.Close()
	})

	t.Run("dial_key_is_not_remote_addr", func(t *testing.T) {
		pd := newPipeDialer(t)
		p := newTestPool(t, pd)
		c := mustDial(t, p, addr)
		remote := c.RemoteAddr()
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
		if _, _, err := p.GetFull(remote); !errors.Is(err, ErrConnNotAvailable) {
			t.Fatalf("按 RemoteAddr 取到了连接：池的键是 dial 地址")
		}
		out, _, err := p.GetFull(addr)
		if err != nil {
			t.Fatalf("按 dial 地址 GetFull: %v", err)
		}
		_ = out.Close()
	})

	t.Run("raw_outlives_pool", func(t *testing.T) {
		pd := newPipeDialer(t)
		p := newTestPool(t, pd)
		c := mustDial(t, p, addr)
		raw, err := c.RawConn()
		if err != nil {
			t.Fatal(err)
		}
		if err := p.Close(); err != nil {
			t.Fatal(err)
		}
		roundTrip(t, raw, pd.Peer(0), "outlive")
		_ = raw.Close()
	})

	t.Run("raw_into_other_pool", func(t *testing.T) {
		pd := newPipeDialer(t)
		p1 := newTestPool(t, pd)
		p2 := newTestPool(t, newPipeDialer(t))
		raw, err := mustDial(t, p1, addr).RawConn()
		if err != nil {
			t.Fatal(err)
		}
		if got := p1.Num(); got != 0 {
			t.Fatalf("p1.Num()=%d, want 0", got)
		}
		if err := p2.Put(raw, addr); err != nil {
			t.Fatalf("p2.Put(raw): %v", err)
		}
		assertCounts(t, p2, addr, 1, 1, 1)
		out, _, err := p2.GetFull(addr)
		if err != nil {
			t.Fatal(err)
		}
		roundTrip(t, out, pd.Peer(0), "moved")
		_ = out.Close()
	})
}

func TestWaitCombinations(t *testing.T) {
	addr := Addr{Net: "tcp", Name: "wait.combo:1"}
	addr2 := Addr{Net: "tcp", Name: "wait.combo:2"}

	t.Run("multiple_waiters_all_woken", func(t *testing.T) {
		p := newTestPool(t, newPipeDialer(t))
		const n = 16
		chs := make([]<-chan WaitStatus, 0, n)
		for i := 0; i < n; i++ {
			chs = append(chs, p.WaitConnIdleGeq(nil, addr, 1))
		}
		putIdlePipe(t, p, addr, 0)
		for i, ch := range chs {
			if st := waitStatus(t, ch); st != WaitSatisfied {
				t.Fatalf("waiter %d = %v, want WaitSatisfied", i, st)
			}
		}
	})

	t.Run("config_makes_condition_impossible", func(t *testing.T) {
		p := newTestPool(t, newPipeDialer(t), func(p *Pool) {
			p.UpdateConfig(func(c *Config) { c.MaxConn = 10 })
		})
		ch := p.WaitConnNumGeq(nil, addr, 4)
		select {
		case st := <-ch:
			t.Fatalf("提前满足: %v", st)
		case <-time.After(30 * time.Millisecond):
		}
		if err := p.UpdateConfig(func(c *Config) { c.MaxConn = 2 }); err != nil {
			t.Fatal(err)
		}
		if st := waitStatus(t, ch); st != WaitErrOther {
			t.Fatalf("MaxConn 降到 2 后 status = %v, want WaitErrOther", st)
		}
	})

	t.Run("other_addr_put_does_not_wake", func(t *testing.T) {
		p := newTestPool(t, newPipeDialer(t))
		ch := p.WaitConnIdleGeq(nil, addr, 1)
		putIdlePipe(t, p, addr2, 0)
		select {
		case st := <-ch:
			t.Fatalf("被别的地址唤醒: %v", st)
		case <-time.After(60 * time.Millisecond):
		}
		putIdlePipe(t, p, addr, 0)
		if st := waitStatus(t, ch); st != WaitSatisfied {
			t.Fatalf("status = %v, want WaitSatisfied", st)
		}
	})

	t.Run("close_wakes_everywhere", func(t *testing.T) {
		p := newTestPool(t, newPipeDialer(t))
		chs := []<-chan WaitStatus{
			p.WaitConnIdleGeq(nil, addr, 1),
			p.WaitConnNumGeq(nil, addr2, 2),
		}
		if err := p.Close(); err != nil {
			t.Fatal(err)
		}
		for i, ch := range chs {
			if st := waitStatus(t, ch); st != WaitPoolClosed {
				t.Fatalf("waiter %d = %v, want WaitPoolClosed", i, st)
			}
		}
	})
}

func TestConcurrentCloseAndMax(t *testing.T) {
	addr := Addr{Net: "tcp", Name: "concurrent.combo:1"}

	t.Run("idempotent_close", func(t *testing.T) {
		pd := newPipeDialer(t)
		p := newTestPool(t, pd)
		c := mustDial(t, p, addr)

		var wg sync.WaitGroup
		for i := 0; i < 16; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := c.Close(); err != nil {
					t.Errorf("Close: %v", err)
				}
			}()
		}
		wg.Wait()

		assertCounts(t, p, addr, 1, 1, 1)
		if peerIsClosed(pd.Peer(0)) {
			t.Fatal("幂等 Close 把对端关掉了")
		}
		if err := c.SetDeadline(time.Now()); !errors.Is(err, net.ErrClosed) {
			t.Fatalf("关闭后的 SetDeadline = %v, want net.ErrClosed", err)
		}
	})

	t.Run("maxconn_race", func(t *testing.T) {
		const max = 4
		pd := newPipeDialer(t)
		p := newTestPool(t, pd, func(p *Pool) {
			p.UpdateConfig(func(c *Config) { c.MaxConn = max })
		})

		var mu sync.Mutex
		var held []Conn
		var wg sync.WaitGroup
		for i := 0; i < 32; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				c, err := p.Dial(addr.Network(), addr.String())
				if err != nil {
					if !errors.Is(err, ErrConnPoolMax) {
						t.Errorf("Dial: %v", err)
					}
					return
				}
				mu.Lock()
				held = append(held, c)
				over := p.Num()
				mu.Unlock()
				if over > max {
					t.Errorf("Num()=%d 超过 MaxConn=%d", over, max)
				}
			}()
		}
		wg.Wait()

		if len(held) != max {
			t.Fatalf("成功拿到 %d 个连接, want %d", len(held), max)
		}
		for _, c := range held {
			if err := c.Close(); err != nil {
				t.Fatal(err)
			}
		}
		assertCounts(t, p, addr, max, max, max)
	})
}

func TestClosedAndNilEdges(t *testing.T) {
	t.Run("nil_ctx_dial", func(t *testing.T) {
		p := newTestPool(t, newPipeDialer(t))
		addr := Addr{Net: "tcp", Name: "edge.nilctx:1"}
		c, err := p.DialContext(nil, addr.Network(), addr.String())
		if err != nil {
			t.Fatalf("DialContext(nil): %v", err)
		}
		_ = c.Close()
	})

	t.Run("bad_network_releases_quota", func(t *testing.T) {
		p := newTestPool(t, newPipeDialer(t), func(p *Pool) {
			p.UpdateConfig(func(c *Config) {
				c.MaxConn = 1
				c.ResolveAddr = ResolveAddr // 换掉什么都收的 testResolver
			})
		})
		if _, err := p.Dial("bogus", "x"); err == nil {
			t.Fatal("不支持的网络应失败")
		}
		if got := p.Num(); got != 0 {
			t.Fatalf("Num()=%d, want 0", got)
		}
		addr := Addr{Net: "tcp", Name: "edge.ok:1"}
		c, err := p.Dial(addr.Network(), addr.String())
		if err != nil {
			t.Fatalf("配额没归还: %v", err)
		}
		_ = c.Close()
	})

	t.Run("zero_value_pool", func(t *testing.T) {
		p := &Pool{}
		if err := p.SetConfig(Config{
			Dialer:      newPipeDialer(t),
			ResolveAddr: testResolver,
			IdleTimeout: time.Minute,
		}); err != nil {
			t.Fatal(err)
		}
		addr := Addr{Net: "tcp", Name: "edge.zero:1"}
		c, err := p.Dial(addr.Network(), addr.String())
		if err != nil {
			t.Fatalf("零值 Pool Dial: %v", err)
		}
		_ = c.Close()
		if got := p.NumIdle(addr); got != 1 {
			t.Fatalf("NumIdle()=%d, want 1", got)
		}
		_ = p.Close()
	})

	t.Run("getfull1_empty", func(t *testing.T) {
		p := newTestPool(t, newPipeDialer(t))
		addr := Addr{Net: "tcp", Name: "edge.empty:1"}
		if _, _, err := p.GetFull1(addr); !errors.Is(err, ErrConnNotAvailable) {
			t.Fatalf("GetFull1 = %v, want ErrConnNotAvailable", err)
		}
		if got := p.Num(); got != 0 {
			t.Fatalf("Num()=%d, want 0", got)
		}
	})

	t.Run("closed_pool_rejects", func(t *testing.T) {
		p := newTestPool(t, newPipeDialer(t))
		addr := Addr{Net: "tcp", Name: "edge.closed:1"}
		if err := p.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := p.Dial(addr.Network(), addr.String()); !errors.Is(err, ErrConnPoolClosed) {
			t.Fatalf("Dial = %v, want ErrConnPoolClosed", err)
		}
		if st := waitStatus(t, p.WaitConnIdleGeq(nil, addr, 1)); st != WaitPoolClosed {
			t.Fatalf("Wait = %v, want WaitPoolClosed", st)
		}
		if err := p.SetConfig(Config{}); !errors.Is(err, ErrConnPoolClosed) {
			t.Fatalf("SetConfig = %v, want ErrConnPoolClosed", err)
		}
	})
}

// RawConn / Close 与在途 Read 的组合：必须解除阻塞，不能挂住。
func TestInFlightReadInterrupt(t *testing.T) {
	addr := Addr{Net: "tcp", Name: "inflight.read:1"}

	t.Run("rawconn_interrupts_read", func(t *testing.T) {
		ed := &enteredDialer{}
		t.Cleanup(ed.closePeers)
		p := newTestPool(t, ed)
		c := mustDial(t, p, addr)

		ec, _ := ed.last()
		if ec == nil {
			t.Fatal("dialer 没有产出连接")
		}

		readErr := make(chan error, 1)
		go func() {
			_, err := c.Read(make([]byte, 1))
			readErr <- err
		}()
		if !waitUntil(t, 2*time.Second, func() bool { return ec.reading.Load() > 0 }) {
			t.Fatal("Read 没有进到 net.Conn")
		}

		rawCh := make(chan error, 1)
		go func() {
			raw, err := c.RawConn()
			if raw != nil {
				_ = raw.Close()
			}
			rawCh <- err
		}()
		select {
		case err := <-rawCh:
			if err == nil {
				t.Fatal("有在途 Read 时 RawConn 仍然交出了连接")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("RawConn 在在途 Read 上挂住了")
		}
		select {
		case <-readErr:
		case <-time.After(2 * time.Second):
			t.Fatal("Read 没有被解除阻塞")
		}
		if got := p.Num(); got != 0 {
			t.Fatalf("Num()=%d, want 0", got)
		}
		if n := p.connNum.Load(); n != 0 {
			t.Fatalf("connNum=%d, want 0", n)
		}
	})

	t.Run("pool_close_interrupts_read", func(t *testing.T) {
		ed := &enteredDialer{}
		t.Cleanup(ed.closePeers)
		p := newTestPool(t, ed)
		c := mustDial(t, p, addr)

		ec, peer := ed.last()
		if ec == nil {
			t.Fatal("dialer 没有产出连接")
		}
		readErr := make(chan error, 1)
		go func() {
			_, err := c.Read(make([]byte, 1))
			readErr <- err
		}()
		if !waitUntil(t, 2*time.Second, func() bool { return ec.reading.Load() > 0 }) {
			t.Fatal("Read 没有进到 net.Conn")
		}

		closed := make(chan error, 1)
		go func() { closed <- p.Close() }()
		select {
		case err := <-closed:
			if err != nil {
				t.Fatalf("Close: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("Read 阻塞时 Close 挂住了")
		}
		select {
		case err := <-readErr:
			if err == nil {
				t.Fatal("Close 之后 Read 返回了 nil")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Close 没有解除 Read 阻塞")
		}
		assertPeerReallyClosed(t, peer)
		if n := p.connNum.Load(); n != 0 {
			t.Fatalf("Close 后 connNum=%d, want 0", n)
		}
	})

	t.Run("cancel_during_dial_keeps_quota", func(t *testing.T) {
		entered := make(chan struct{})
		var once sync.Once
		d := dialFunc(func(ctx context.Context, network, address string) (net.Conn, error) {
			once.Do(func() { close(entered) })
			<-ctx.Done()
			return nil, ctx.Err()
		})
		p := newTestPool(t, d, func(p *Pool) {
			p.UpdateConfig(func(c *Config) { c.MaxConn = 1 })
		})
		ctx, cancel := context.WithCancel(context.Background())
		res := make(chan error, 1)
		go func() {
			_, err := p.DialContext(ctx, addr.Network(), addr.String())
			res <- err
		}()
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			cancel()
			t.Fatal("dial 没有开始")
		}
		cancel()
		if err := <-res; !errors.Is(err, context.Canceled) {
			t.Fatalf("DialContext = %v, want context.Canceled", err)
		}
		if n := p.connNum.Load(); n != 0 {
			t.Fatalf("connNum=%d, want 0", n)
		}
	})
}

// 混合操作压力 + 结束后的一致性检查。
func TestMixedStress(t *testing.T) {
	addr := Addr{Net: "tcp", Name: "stress.mixed:1"}
	pd := newPipeDialer(t)
	p := newTestPool(t, pd, func(p *Pool) {
		p.UpdateConfig(func(c *Config) {
			c.IdleTimeout = time.Minute
			c.IdleConn = 16
			c.MaxConn = 32
		})
	})

	const workers = 8
	const iters = 25
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			dial := func() (Conn, bool) {
				c, err := p.Dial(addr.Network(), addr.String())
				if err != nil {
					if errors.Is(err, ErrConnPoolMax) || errors.Is(err, ErrConnPoolClosed) {
						return nil, false
					}
					t.Errorf("Dial: %v", err)
					return nil, false
				}
				return c, true
			}
			for i := 0; i < iters; i++ {
				switch (w + i) % 4 {
				case 0, 1:
					if c, ok := dial(); ok {
						_ = c.Close()
					}
				case 2:
					if c, ok := dial(); ok {
						c.Discard()
						_ = c.Close()
					}
				case 3:
					c, ok := dial()
					if !ok {
						continue
					}
					raw, err := c.RawConn()
					if err != nil {
						_ = c.Close()
						continue
					}
					_ = raw.Close()
				}
			}
		}(w)
	}

	var bg sync.WaitGroup
	bg.Add(2)
	go func() { // 配置在安全范围内滚动
		defer bg.Done()
		for i := 0; i < 40; i++ {
			if err := p.UpdateConfig(func(c *Config) { c.IdleConn = 8 + i%9 }); err != nil {
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	go func() { // 等待者反复注册/取消
		defer bg.Done()
		for i := 0; i < 40; i++ {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Millisecond)
			ch := p.WaitConnIdleGeq(ctx, addr, 100)
			select {
			case <-ch:
			case <-ctx.Done():
			}
			cancel()
		}
	}()

	wg.Wait()
	bg.Wait()

	if n := p.connNum.Load(); n < 0 {
		t.Fatalf("并发出错时 connNum=%d 出现负漂移（Num()=%d 掩盖了它）", n, p.Num())
	}
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := p.Num(); got != 0 {
		t.Fatalf("Close 后 Num()=%d, want 0", got)
	}
	if n := p.connNum.Load(); n != 0 {
		t.Fatalf("Close 后 connNum=%d, want 0", n)
	}

	calls := pd.Calls()
	for i := 0; i < calls; i++ {
		peer := pd.Peer(i)
		if peer == nil {
			continue
		}
		if !waitUntil(t, 1500*time.Millisecond, func() bool { return peerIsClosed(peer) }) {
			t.Fatalf("连接 #%d 的对端没有被关闭（泄漏）", i)
		}
	}
}

// ---------------------------------------------------------------------------
// 基准
// ---------------------------------------------------------------------------

func BenchmarkCombinations(b *testing.B) {
	resolver := testResolver

	b.Run("RawConnPutCycle", func(b *testing.B) {
		pd := &pipeDialer{}
		p := New(Config{Dialer: pd, ResolveAddr: resolver, IdleTimeout: time.Minute})
		defer func() { p.Close(); pd.closePeers() }()
		addr := Addr{Net: "tcp", Name: "bench.rawput:1"}

		c, err := p.Dial(addr.Network(), addr.String())
		if err != nil {
			b.Fatal(err)
		}
		raw, err := c.RawConn()
		if err != nil {
			b.Fatal(err)
		}
		if err := p.Put(raw, addr); err != nil {
			b.Fatal(err)
		}

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			conn, pending, err := p.GetFull(addr)
			if err != nil {
				b.Fatal(err)
			}
			_ = pending
			if err := p.Put(conn, addr); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("WaitRegisterCancel", func(b *testing.B) {
		p := New(Config{Dialer: echoDialer{}, ResolveAddr: resolver, IdleTimeout: time.Minute})
		defer func() { p.Close() }()
		addr := Addr{Net: "tcp", Name: "bench.wait:1"}

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			ctx, cancel := context.WithCancel(context.Background())
			ch := p.WaitConnIdleGeq(ctx, addr, 10)
			cancel()
			<-ch
		}
	})

	b.Run("MultiAddrDialClose", func(b *testing.B) {
		pd := &pipeDialer{}
		p := New(Config{Dialer: pd, ResolveAddr: resolver, IdleTimeout: time.Minute})
		defer func() { p.Close(); pd.closePeers() }()
		names := []string{"a:1", "a:2", "a:3", "a:4", "a:5", "a:6", "a:7", "a:8"}

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			addr := Addr{Net: "tcp", Name: names[i%len(names)]}
			c, err := p.Dial(addr.Network(), addr.String())
			if err != nil {
				b.Fatal(err)
			}
			if err := c.Close(); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("ParallelDialSetDeadlineReadClose", func(b *testing.B) {
		p := New(Config{Dialer: echoDialer{}, ResolveAddr: resolver, IdleTimeout: time.Minute})
		defer func() { p.Close() }()
		addr := Addr{Net: "tcp", Name: "bench.par:1"}

		b.ReportAllocs()
		b.SetBytes(1)
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			var one [1]byte
			for pb.Next() {
				c, err := p.Dial(addr.Network(), addr.String())
				if err != nil {
					b.Error(err)
					return
				}
				if err := c.SetDeadline(time.Now().Add(time.Second)); err != nil {
					_ = c.Close()
					b.Error(err)
					return
				}
				if _, err := c.Write(one[:]); err != nil {
					_ = c.Close()
					b.Error(err)
					return
				}
				if _, err := io.ReadFull(c, one[:]); err != nil {
					_ = c.Close()
					b.Error(err)
					return
				}
				if err := c.Close(); err != nil {
					b.Error(err)
					return
				}
			}
		})
	})
}
