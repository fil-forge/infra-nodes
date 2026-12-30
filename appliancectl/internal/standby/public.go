package standby

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/fil-forge/infra-nodes/appliancectl/internal/node"
)

// newPublicClient is a client for requests to public names. With an address it
// connects there in place of what DNS says, as curl --resolve does.
func newPublicClient(h *node.Host, address string) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DisableKeepAlives: true,
			TLSClientConfig:   &tls.Config{RootCAs: h.Roots},
			DialContext: func(ctx context.Context, network, named string) (net.Conn, error) {
				if address != "" {
					named = net.JoinHostPort(address, "443")
				}
				return h.Dial(ctx, network, named)
			},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// send makes a request. Its error leaves the URL out, which may hold a secret.
func send(client *http.Client, request *http.Request) (*http.Response, error) {
	response, err := client.Do(request)
	var failure *url.Error
	if errors.As(err, &failure) {
		err = failure.Err
	}
	return response, err
}

// nodeStatus is what the status document says that is read here.
// publish_node_status in scripts/host/lib.sh writes it.
type nodeStatus struct {
	Machine  string
	Projects struct {
		Reconcile struct{ Revision string }
	}
}

// otherAnswer is why an answer at a public name is no status document. Whatever
// it says, something answered there.
type otherAnswer struct{ error }

func readNodeStatus(ctx context.Context, client *http.Client, host string) (nodeStatus, error) {
	var status nodeStatus
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+host+"/.well-known/filone-node-status.json", nil)
	if err != nil {
		return status, err
	}
	response, err := send(client, request)
	if err != nil {
		return status, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return status, otherAnswer{fmt.Errorf("%s answered with status %d", host, response.StatusCode)}
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&status); err != nil {
		return status, otherAnswer{fmt.Errorf("%s serves no status document: %w", host, err)}
	}
	return status, nil
}

// readSecret reads a field of a secret of this node from OpenBao.
func readSecret(h *node.Host, secret, field string) (string, error) {
	missing := fmt.Sprintf("OpenBao has no filone/%s#%s", secret, field)
	client, err := h.Bao()
	if err != nil {
		return "", err
	}
	stored, err := client.KVv2("filone").Get(context.Background(), secret)
	if err != nil {
		return "", fmt.Errorf("%s: %w", missing, err)
	}
	value, _ := stored.Data[field].(string)
	if value = strings.TrimSpace(value); value == "" {
		return "", errors.New(missing)
	}
	return value, nil
}

// checkChainRPC opens a WebSocket with the node's token. A plain HTTPS request
// would be answered for any token, so it proves nothing.
func checkChainRPC(h *node.Host) (string, error) {
	endpoint, err := url.Parse(h.Var("LOTUS_RPC_URL"))
	if err != nil || endpoint.Scheme != "wss" || endpoint.Host == "" {
		return "", errors.New("LOTUS_RPC_URL in node.env is no wss:// URL")
	}
	token, err := readSecret(h, "external", "chain_rpc_token")
	if err != nil {
		return "", err
	}
	endpoint.Scheme = "https"
	request := &http.Request{Method: http.MethodGet, URL: endpoint, Header: http.Header{
		"Authorization": {"Bearer " + token}, "Connection": {"Upgrade"}, "Upgrade": {"websocket"},
		"Sec-Websocket-Version": {"13"}, "Sec-Websocket-Key": {"dGhlIHNhbXBsZSBub25jZQ=="},
	}}
	response, err := send(newPublicClient(h, ""), request)
	if err != nil {
		return "", fmt.Errorf("%s does not answer: %w", endpoint.Host, err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusSwitchingProtocols {
		return "", fmt.Errorf("%s answered with status %d, not 101; 403 is a refused token", endpoint.Host, response.StatusCode)
	}
	return endpoint.Host + " accepts the node's token", nil
}

// checkRegistrar takes any answer: a failover needs the registrar within reach.
func checkRegistrar(h *node.Host) (string, error) {
	endpoint, err := url.Parse(h.Var("REGISTRAR_URL"))
	if err != nil || endpoint.Host == "" {
		return "", errors.New("REGISTRAR_URL in node.env is no URL")
	}
	response, err := send(newPublicClient(h, ""), &http.Request{Method: http.MethodGet, URL: endpoint})
	if err != nil {
		return "", fmt.Errorf("%s does not answer: %w", endpoint.Host, err)
	}
	response.Body.Close()
	return endpoint.Host + " answers", nil
}
