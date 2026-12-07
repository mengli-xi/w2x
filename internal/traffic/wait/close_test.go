package wait

import (
	"context"
	"errors"
	"testing"
	"time"

	"w2x/internal/traffic/source"
	"w2x/internal/whistle/getdata"
)

// closingGetData 在真实端口契约上记录连接池收尾次数。
type closingGetData struct {
	source.GetData
	closed int
}

// CloseIdleConnections 记录 get-data 连接池的释放次数。
func (c *closingGetData) CloseIdleConnections() { c.closed++ }

// closingIdentity 记录身份端口的连接池收尾次数。
type closingIdentity struct {
	IdentityProbe
	closed int
}

// CloseIdleConnections 记录身份连接池的释放次数。
func (c *closingIdentity) CloseIdleConnections() { c.closed++ }

// TestObservationClosesOwnedPorts 验证准备成功转移资源，准备失败则就地收尾；Close 自身仍幂等。
func TestObservationClosesOwnedPorts(t *testing.T) {
	for _, name := range []string{"abandoned before run", "identity factory failure", "probe failure"} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, runningState(fixtureIncarnation))
			client := &closingGetData{GetData: h.getdata}
			identity := &closingIdentity{IdentityProbe: h.identity}
			h.entry.deps.GetData = func(int) (source.GetData, error) { return client, nil }
			h.entry.deps.Identity = func(int) (IdentityProbe, error) {
				if name == "identity factory failure" {
					return nil, errors.New("identity unavailable")
				}
				return identity, nil
			}
			h.getdata.setHandle(func(getdata.Request) (*getdata.Response, error) {
				if name == "probe failure" {
					return nil, errors.New("probe failed")
				}
				return probeResponse(nil, fixtureServerPID), nil
			})
			observation, err := h.entry.Prepare(context.Background(), options(t, "example.test", 1, time.Second))
			if name == "abandoned before run" {
				if err != nil {
					t.Fatal(err)
				}
				if client.closed != 0 || identity.closed != 0 {
					t.Fatal("ports closed before ownership transfer")
				}
				observation.Close()
				observation.Close()
			} else if err == nil || observation != nil {
				t.Fatalf("Prepare = %v, %v; want failure", observation, err)
			}
			wantIdentity := 1
			if name == "identity factory failure" {
				wantIdentity = 0
			}
			if client.closed != 1 || identity.closed != wantIdentity {
				t.Fatalf("close calls: get-data=%d identity=%d", client.closed, identity.closed)
			}
		})
	}
}
