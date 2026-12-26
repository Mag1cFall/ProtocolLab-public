package aistudio

import (
	"context"
	"errors"
	"fmt"
	"io"
	stdhttp "net/http"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// networkChanges 是让现有连接不再接新请求的两种情况
var networkChanges = map[string]func(*resendServer){
	"本机地址变化": (*resendServer).move,
	"睡眠醒来":   func(server *resendServer) { server.sleep(time.Hour) },
}

// TestNetworkChangeUsesNewConnection 网络变化或睡眠醒来后第一个请求立即用新连接，不等已断开的旧连接
func TestNetworkChangeUsesNewConnection(t *testing.T) {
	for name, change := range networkChanges {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server := &resendServer{}
				transport := server.transport(t, echo)
				if _, _, err := fetch(t.Context(), transport, ""); err != nil {
					t.Fatal(err)
				}
				server.silence()
				change(server)
				body, elapsed, err := fetch(t.Context(), transport, "正文")
				if err != nil || body != "正文完成" || elapsed != 0 || len(server.dials) != 2 {
					t.Errorf("读到 %q、%v，用时 %v，建立了 %d 条连接", body, err, elapsed, len(server.dials))
				}
			})
		})
	}
}

// TestNetworkChangeFailsWaitingRequest 正在等响应的请求在变化后一次检查间隔加 firefoxPingTimeout 内以连接断开失败
func TestNetworkChangeFailsWaitingRequest(t *testing.T) {
	for name, change := range networkChanges {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server := &resendServer{}
				transport := server.transport(t, echo)
				if _, _, err := fetch(t.Context(), transport, ""); err != nil {
					t.Fatal(err)
				}
				server.silence()
				time.AfterFunc(2500*time.Millisecond, func() { change(server) })
				_, elapsed, err := fetch(t.Context(), transport, "正文")
				if want := 3*time.Second + firefoxPingTimeout; err == nil || elapsed != want {
					t.Errorf("错误为 %v，用时 %v，应为 %v", err, elapsed, want)
				}
			})
		})
	}
}

// TestNetworkChangeKeepsStream 正在接收响应的连接在网络变化后读完全部内容才发送 GOAWAY 并关闭，之后的请求用新连接；距上次收到数据不足 networkIdleThreshold 时不发送 PING
func TestNetworkChangeKeepsStream(t *testing.T) {
	const length = 30 * time.Second
	for name, test := range map[string]struct {
		interval time.Duration
		frames   []string
	}{"每秒一段": {time.Second, []string{"PING", "GOAWAY"}}, "每 0.1 秒一段": {100 * time.Millisecond, []string{"GOAWAY"}}} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server := &resendServer{}
				transport := server.transport(t, func(writer stdhttp.ResponseWriter, _ *stdhttp.Request) {
					for range length / test.interval {
						_, _ = io.WriteString(writer, "段")
						writer.(stdhttp.Flusher).Flush()
						time.Sleep(test.interval)
					}
				})
				time.AfterFunc(5550*time.Millisecond, func() {
					server.move()
					go func() { _, _, _ = fetch(t.Context(), transport, "") }()
				})
				body, _, err := fetch(t.Context(), transport, "")
				if want := int(length/test.interval) * len("段"); err != nil || len(body) != want {
					t.Errorf("读到 %d 字节、%v，应为 %d", len(body), err, want)
				}
				ended := time.Now()
				time.Sleep(time.Minute)
				frames, at := server.dials[0].frames()
				if len(server.dials) != 2 || !slices.Equal(frames, test.frames) || at[len(at)-1].Before(ended) {
					t.Errorf("建立了 %d 条连接，旧连接上发出 %v，时刻 %v，响应结束于 %v", len(server.dials), frames, at, ended)
				}
			})
		})
	}
}

// TestNetworkChangeClosesIdleConnection 没有请求的连接在网络变化后依次发送 PING 与 GOAWAY 并立即关闭，刚收到过数据时只发送 GOAWAY
func TestNetworkChangeClosesIdleConnection(t *testing.T) {
	for idle, want := range map[time.Duration][]string{time.Second: {"PING", "GOAWAY"}, 100 * time.Millisecond: {"GOAWAY"}} {
		t.Run(idle.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server := &resendServer{}
				transport := server.transport(t, echo)
				for range 2 {
					if _, _, err := fetch(t.Context(), transport, "正文"); err != nil {
						t.Fatal(err)
					}
					time.Sleep(idle)
					server.move()
				}
				if frames, _ := server.dials[0].frames(); !slices.Equal(frames, want) {
					t.Errorf("旧连接上发出 %v，应为 %v", frames, want)
				}
			})
		})
	}
}

// TestNetworkUnchangedKeepsConnection 本机地址与睡眠时长不变时一直使用同一条连接
func TestNetworkUnchangedKeepsConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := &resendServer{address: "以太网 192.0.2.1"}
		transport := server.transport(t, echo)
		for range 20 {
			if _, _, err := fetch(t.Context(), transport, "正文"); err != nil {
				t.Fatal(err)
			}
			time.Sleep(30 * time.Second)
		}
		if len(server.dials) != 1 {
			t.Errorf("建立了 %d 条连接，应为 1", len(server.dials))
		}
	})
}

// TestOutageKeepsRequests 断网后以原来的地址恢复，正在接收与正在等的响应都在上游重传后收完；期间后台一直在发可重发的请求
func TestOutageKeepsRequests(t *testing.T) {
	const local, virtual, tunnel = "以太网 192.0.2.1", "vEthernet 172.16.0.1", "TUN 198.18.0.1"
	for name, network := range map[string]struct{ address, route, left, leftRoute string }{
		"只有一块网卡":  {local, "192.0.2.1", "", ""},
		"另有虚拟网卡":  {local + "\n" + virtual, "192.0.2.1", virtual, ""},
		"经虚拟网卡代理": {tunnel + "\n" + local, "198.18.0.1", tunnel, "198.18.0.1"},
	} {
		for _, length := range []time.Duration{2 * time.Second, 10 * time.Second, 19 * time.Second} {
			for scene, before := range map[string]string{"流式途中": "前半", "等响应": ""} {
				t.Run(fmt.Sprintf("%s/%v/%s", name, length, scene), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						server := &resendServer{address: network.address, route: network.route}
						transport := server.transport(t, func(writer stdhttp.ResponseWriter, request *stdhttp.Request) {
							if request.Method == stdhttp.MethodGet {
								return
							}
							_, _ = io.WriteString(writer, before)
							if before != "" {
								writer.(stdhttp.Flusher).Flush()
							}
							time.Sleep(3 * time.Second)
							_, _ = io.WriteString(writer, "后半")
						})
						if _, _, err := fetch(t.Context(), transport, ""); err != nil {
							t.Fatal(err)
						}
						// 上游重传的间隔随断网时长增加，恢复后最晚再过同样的时长送达
						time.AfterFunc(time.Second, func() {
							time.AfterFunc(length, server.unplug(network.left, network.leftRoute, length))
						})
						started := time.Now()
						ctx, stop := context.WithCancel(t.Context())
						var background sync.WaitGroup
						background.Go(func() {
							for ctx.Err() == nil {
								time.Sleep(500 * time.Millisecond)
								_, _, _ = fetch(withResend(ctx), transport, "")
							}
						})
						body, _, err := fetch(t.Context(), transport, "正文")
						if want := max(3*time.Second, time.Second+2*length); body != before+"后半" || err != nil || time.Since(started) != want {
							t.Errorf("读到 %q，错误 %v，用时 %v，应为 %v", body, err, time.Since(started), want)
						}
						stop()
						background.Wait()
					})
				})
			}
		}
	}
}

// TestIdleConnectionSilent 闲置后静默断开的连接上，不能重发的请求在 PING 之后 firefoxPingTimeout 失败，用时与闲置多久无关
func TestIdleConnectionSilent(t *testing.T) {
	for _, idle := range []time.Duration{0, 10 * time.Second, 20 * time.Second, 30 * time.Second} {
		t.Run(idle.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server := &resendServer{address: "以太网 192.0.2.1", route: "192.0.2.1"}
				transport := server.transport(t, echo)
				if _, _, err := fetch(t.Context(), transport, ""); err != nil {
					t.Fatal(err)
				}
				time.Sleep(idle)
				server.silence()
				var other sync.WaitGroup
				other.Go(func() {
					if _, _, err := fetch(withResend(t.Context()), transport, ""); err != nil {
						t.Error(err)
					}
				})
				_, elapsed, err := fetch(t.Context(), transport, "正文")
				if want := replyCheckDelay + firefoxPingTimeout; !errors.Is(err, errConnSilent) || elapsed != want {
					t.Errorf("错误 %v，用时 %v，应为 %v", err, elapsed, want)
				}
				other.Wait()
			})
		})
	}
}

// TestOutageAfterIdle 连接闲置后断网，断网途中先发出可重发的请求、后发出不能重发的请求，恢复后等到上游重传的数据送达
func TestOutageAfterIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const length = 20 * time.Second
		server := &resendServer{address: "以太网 192.0.2.1", route: "192.0.2.1"}
		transport := server.transport(t, echo)
		if _, _, err := fetch(t.Context(), transport, ""); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Second)
		time.AfterFunc(length, server.unplug("", "", length))
		var other sync.WaitGroup
		other.Go(func() { _, _, _ = fetch(withResend(t.Context()), transport, "") })
		time.Sleep(15 * time.Second)
		body, elapsed, err := fetch(t.Context(), transport, "正文")
		if want := 2*length - 15*time.Second; body != "正文完成" || err != nil || elapsed != want {
			t.Errorf("读到 %q，错误 %v，用时 %v，应为 %v", body, err, elapsed, want)
		}
		other.Wait()
	})
}

// TestOutageRecovery 断网恢复后的第一个请求：地址没变而旧连接仍通时继续用它，不通时在 replyCheckTimeout 后用新连接，地址变了时立即用新连接
func TestOutageRecovery(t *testing.T) {
	for name, test := range map[string]struct {
		silent, moved bool
		elapsed       time.Duration
		dials         int
	}{
		"地址没变，旧连接仍通": {false, false, 0, 1},
		"地址没变，旧连接不通": {true, false, replyCheckTimeout, 2},
		"地址变了":       {true, true, 0, 2},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server := &resendServer{address: "以太网 192.0.2.1", route: "192.0.2.1"}
				transport := server.transport(t, echo)
				if _, _, err := fetch(t.Context(), transport, ""); err != nil {
					t.Fatal(err)
				}
				time.Sleep(time.Second)
				restore := server.unplug("", "", 0)
				transport.pool.followNetwork()
				time.Sleep(10 * time.Second)
				if test.silent {
					server.silence()
				}
				restore()
				synctest.Wait()
				if frames, _ := server.dials[0].frames(); len(frames) != 0 {
					t.Errorf("断网期间发出 %v", frames)
				}
				if test.moved {
					server.move()
				}
				_, elapsed, err := fetch(t.Context(), transport, "正文")
				if err != nil || elapsed != test.elapsed || len(server.dials) != test.dials {
					t.Errorf("错误 %v，用时 %v，建立了 %d 条连接", err, elapsed, len(server.dials))
				}
			})
		})
	}
}

// TestAddressRemoved 少一个地址而访问外网所用的地址不变时继续使用原来的连接，改用另一个地址时换新连接
func TestAddressRemoved(t *testing.T) {
	for name, test := range map[string]struct {
		left, route string
		dials       int
	}{"出口不变": {"以太网 192.0.2.1", "192.0.2.1", 1}, "出口改变": {"WLAN 198.51.100.1", "198.51.100.1", 2}} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server := &resendServer{address: "WLAN 198.51.100.1\n以太网 192.0.2.1", route: "192.0.2.1"}
				transport := server.transport(t, echo)
				for range 2 {
					if _, _, err := fetch(t.Context(), transport, ""); err != nil {
						t.Fatal(err)
					}
					server.mu.Lock()
					server.address, server.route = test.left, test.route
					server.mu.Unlock()
				}
				if len(server.dials) != test.dials {
					t.Errorf("建立了 %d 条连接，应为 %d", len(server.dials), test.dials)
				}
			})
		})
	}
}
