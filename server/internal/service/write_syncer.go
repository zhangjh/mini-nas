package service

import (
	"log"
	"sync"
	"time"
)

// defaultFsyncBatch 是默认的批量刷盘间隔。
//
// 2s 是持久性与吞吐的折中：进程崩溃不会丢数据（页缓存由内核持有），只有
// 断电/内核崩溃才可能丢失最近 2s 内提交的文件。需要更强持久性可调小。
const defaultFsyncBatch = 2 * time.Second

// writeSyncer 把「每文件 fsync」改成「按目录批量 syncfs」。
//
// 上传提交（rename）后只登记目标目录；静默窗口到期后对这批目录逐个调用
// syncfs，把文件系统上的脏页一次刷盘。大批量同步时，系统调用和磁盘等待
// 从「每文件一次」降到「每批每目录一次」，提交路径不再被单文件刷盘阻塞。
//
// 相比逐文件 fsync，代价是 commit 返回后到下次 flush 之间的内容仍在页缓存。
// 进程重启不会丢（内核持有页缓存），断电可能丢这个窗口内的文件。
//
// 实现上用单个后台 goroutine 消费，避免定时器回调与 mark/close 并发带来的
// 竞态：mark 只往 dirty 里放目录并踢一下（带防抖），worker 在静默 delay 后
// 统一 drain；close 关闭 quit 并等 worker 把剩余目录刷完再返回。
type writeSyncer struct {
	mu     sync.Mutex
	delay  time.Duration
	dirty  map[string]struct{}
	closed bool

	kick chan struct{}
	quit chan struct{}
	done chan struct{}
}

func newWriteSyncer(delay time.Duration) *writeSyncer {
	s := &writeSyncer{
		delay: delay,
		dirty: make(map[string]struct{}),
		kick:  make(chan struct{}, 1),
		quit:  make(chan struct{}),
		done:  make(chan struct{}),
	}
	go s.run()
	return s
}

// setDelay 运行期调整批量刷盘间隔；d <= 0 表示关闭（不再显式 syncfs）。
func (s *writeSyncer) setDelay(d time.Duration) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.delay = d
	s.mu.Unlock()
}

// mark 登记一个待刷盘的目录，并踢一下 worker。
func (s *writeSyncer) mark(dir string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.closed || s.delay <= 0 {
		s.mu.Unlock()
		return
	}
	s.dirty[dir] = struct{}{}
	s.mu.Unlock()

	select {
	case s.kick <- struct{}{}:
	default:
		// 已有一个待处理的 kick，worker 会读到最新 dirty，无需再踢。
	}
}

// run 是 worker 主循环：收到 kick 后等一个静默窗口再 drain，期间新 kick
// 会重置窗口，符合「一批写入安静下来后再统一刷盘」的语义。
func (s *writeSyncer) run() {
	defer close(s.done)
	for {
		select {
		case <-s.quit:
			s.drain()
			return
		case <-s.kick:
		}

		s.mu.Lock()
		delay := s.delay
		s.mu.Unlock()

		if delay > 0 {
			timer := time.NewTimer(delay)
		debounce:
			for {
				select {
				case <-s.quit:
					timer.Stop()
					s.drain()
					return
				case <-s.kick:
					if !timer.Stop() {
						<-timer.C
					}
					timer.Reset(delay)
				case <-timer.C:
					break debounce
				}
			}
		}

		s.drain()
	}
}

// drain 反复取出 dirty 中的目录逐个 syncfs，直到没有新目录进来。
func (s *writeSyncer) drain() {
	for {
		s.mu.Lock()
		dirs := s.dirty
		s.dirty = make(map[string]struct{})
		s.mu.Unlock()

		if len(dirs) == 0 {
			return
		}
		for dir := range dirs {
			if err := syncfsPath(dir); err != nil {
				log.Printf("batch fsync %s: %v", dir, err)
			}
		}
	}
}

// close 停止 worker，等它把剩余目录刷完。
func (s *writeSyncer) close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.mu.Unlock()

	close(s.quit)
	<-s.done
}
