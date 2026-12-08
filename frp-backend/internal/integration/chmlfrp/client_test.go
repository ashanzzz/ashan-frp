package chmlfrp

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"ashan-frp/internal/domain"
	"github.com/stretchr/testify/require"
)

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func newTestClient(rt http.RoundTripper) *Client {
	client := NewClient("token")
	client.token = "token"
	client.http = &http.Client{Transport: rt}
	return client
}

func response(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}
}

func TestClient_GetNodes_returnsErrorOnTransportFailure(t *testing.T) {
	client := newTestClient(roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("boom")
	}))

	_, err := client.GetNodes()
	require.Error(t, err)
	require.Contains(t, err.Error(), "boom")
}

func TestClient_GetTunnels_returnsErrorOnInvalidJSON(t *testing.T) {
	client := newTestClient(roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return response(http.StatusOK, "not-json"), nil
	}))

	_, err := client.GetTunnels()
	require.Error(t, err)
}

// A non-JSON body (nginx HTML, empty body) proves nothing about success. The old
// code fell through to a tunnel lookup, failed to find the name, and returned the
// name as if creation had worked — which is how a dead V1 endpoint stayed hidden.
func TestClient_CreateTunnel_rejectsNonJSONResponse(t *testing.T) {
	client := newTestClient(roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		require.Equal(t, "/create_tunnel", req.URL.Path)
		return response(http.StatusOK, "<html><center><h1>404 Not Found</h1></center></html>"), nil
	}))

	_, err := client.CreateTunnel(domain.ChmlFrpCreateTunnelReq{
		TunnelName: "demo",
		PortType:   "https",
		Node:       "1",
		LocalIP:    "127.0.0.1",
		LocalPort:  8080,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "unparseable")
}

// ChmlFrp answers HTTP 200 even for rejected requests, so the JSON code is the verdict.
func TestClient_CreateTunnel_surfacesUpstreamRejection(t *testing.T) {
	client := newTestClient(roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		require.Equal(t, "/create_tunnel", req.URL.Path)
		return response(http.StatusOK, `{"msg":"隧道名不符合规范，仅允许字母、数字和下划线","code":400,"state":"error"}`), nil
	}))

	_, err := client.CreateTunnel(domain.ChmlFrpCreateTunnelReq{
		TunnelName: "bad name",
		PortType:   "https",
		Node:       "1",
		LocalIP:    "127.0.0.1",
		LocalPort:  8080,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "隧道名不符合规范")
}

func TestClient_CreateTunnel_returnsErrorWhenTunnelLookupFails(t *testing.T) {
	client := newTestClient(roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/create_tunnel":
			return response(http.StatusOK, `{"code":200,"msg":"隧道创建成功","data":{"id":383019}}`), nil
		case "/tunnel":
			return nil, errors.New("lookup failed")
		default:
			return nil, errors.New("unexpected request " + req.URL.Path)
		}
	}))

	_, err := client.CreateTunnel(domain.ChmlFrpCreateTunnelReq{
		TunnelName: "demo",
		PortType:   "tcp",
		Node:       "1",
		LocalIP:    "127.0.0.1",
		LocalPort:  8080,
		RemotePort: 9000,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "lookup")
}

func TestClient_DeleteTunnel_returnsErrorOnHTTPStatus(t *testing.T) {
	client := newTestClient(roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return response(http.StatusInternalServerError, "fail"), nil
	}))

	err := client.DeleteTunnel("123")
	require.Error(t, err)
}

func TestClient_GetConfig_returnsErrorOnInvalidJSON(t *testing.T) {
	client := newTestClient(roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return response(http.StatusOK, "not-json"), nil
	}))

	_, err := client.GetConfig("node-a")
	require.Error(t, err)
}

func TestClient_GetConfig_returnsErrorWhenAPISignalsFailure(t *testing.T) {
	client := newTestClient(roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return response(http.StatusOK, `{"success":false,"message":"bad"}`), nil
	}))

	_, err := client.GetConfig("node-a")
	require.Error(t, err)
}

func TestClient_DeleteTunnel_V2_GET(t *testing.T) {
	client := newTestClient(roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		require.Equal(t, "GET", req.Method)
		require.Equal(t, "/delete_tunnel", req.URL.Path)
		require.Equal(t, "1001", req.URL.Query().Get("tunnelid"))
		require.Equal(t, "Bearer token", req.Header.Get("Authorization"))
		return response(http.StatusOK, `{"code":200,"msg":"删除成功"}`), nil
	}))

	err := client.DeleteTunnel("1001")
	require.NoError(t, err)
}

func TestClient_UpdateTunnel_V2_POST(t *testing.T) {
	client := newTestClient(roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		require.Equal(t, "POST", req.Method)
		require.Equal(t, "/update_tunnel", req.URL.Path)
		require.Equal(t, "Bearer token", req.Header.Get("Authorization"))
		return response(http.StatusOK, `{"code":200,"message":"修改成功"}`), nil
	}))

	err := client.UpdateTunnel("1001", "drive", "河南多线", "192.168.8.11", "https", 30004, "drive.335356119.xyz", 0)
	require.NoError(t, err)
}

// ChmlFrp rejects any remoteport field on http/https tunnels
// ("在 http/https 类型下不能提供远程端口(remoteport)参数"). Sending it as 0 made every
// node migration fail upstream while the caller still moved DNS and frpc.
func TestClient_UpdateTunnel_omitsRemotePortForWebTunnels(t *testing.T) {
	var bodies []string
	client := newTestClient(roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(req.Body)
		bodies = append(bodies, string(body))
		return response(200, `{"code":200,"msg":"ok"}`), nil
	}))

	require.NoError(t, client.UpdateTunnel("330573", "pw", "南京多线", "192.168.8.11", "https", 30001, "pw.335356119.xyz", 0))
	require.Len(t, bodies, 1)
	require.NotContains(t, bodies[0], "remoteport")
	require.Contains(t, bodies[0], `"node":"南京多线"`)
	require.Contains(t, bodies[0], `"localport":30001`)

	bodies = nil
	require.NoError(t, client.UpdateTunnel("330574", "ssh", "南京多线", "192.168.8.11", "tcp", 22, "", 22022))
	require.Len(t, bodies, 1)
	require.Contains(t, bodies[0], `"remoteport":22022`)
}

// A 200 with an HTML body is not a deletion. bodySignalsFailure() only inspects
// JSON, so without a status + schema check an nginx error page reads as success.
func TestClient_DeleteTunnel_rejectsNonJSONResponse(t *testing.T) {
	client := newTestClient(roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return response(http.StatusOK, "<html><h1>404 Not Found</h1></html>"), nil
	}))

	err := client.DeleteTunnel("123")
	require.Error(t, err)
	require.Contains(t, err.Error(), "unparseable")
}

func TestClient_DeleteTunnel_treatsMissingTunnelAsSuccess(t *testing.T) {
	client := newTestClient(roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return response(http.StatusOK, `{"code":404,"msg":"隧道不存在"}`), nil
	}))

	require.NoError(t, client.DeleteTunnel("123"))
}

// "不属于" means the tunnel belongs to another account: reporting success would let
// the control plane delete its local row while the upstream tunnel keeps running.
func TestClient_DeleteTunnel_rejectsForeignTunnel(t *testing.T) {
	client := newTestClient(roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return response(http.StatusOK, `{"code":403,"msg":"该隧道不属于你"}`), nil
	}))

	require.Error(t, client.DeleteTunnel("123"))
}
