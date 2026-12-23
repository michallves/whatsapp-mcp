package main

// The catalog of the connected account is managed the way WhatsApp Web does it: GraphQL calls with a short-lived
// token that WhatsApp gives to the linked session (request, pushed nonce, exchange). The token lives in memory only.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/types"
	waLog "go.mau.fi/whatsmeow/util/log"
)

const (
	docPublicCatalog = "29516483177936279"
	docOwnCatalog    = "9957894520961099"
	docAddProduct    = "24249359867999500"
	docEditProduct   = "9889773371084956"
	docDeleteProduct = "9376108569185474"

	catalogNonceTimeout  = 30 * time.Second
	maxCatalogAnswerSize = 16 << 20
	invalidTokenCode     = 190
	genericFailureCode   = 400
)

var (
	catalogOwnerURL       = "https://graph.facebook.com/graphql"
	errCatalogRecovery    = errors.New("the owner has to confirm the account on the phone before managing the catalog")
	errCatalogTokenDenied = errors.New("WhatsApp refused the catalog token")
	catalogNonces         = &nonceInbox{}
	catalogTokens         catalogTokenCache
)

type catalogToken struct {
	value   string
	actorID string
}

type catalogTokenCache struct {
	mu    sync.Mutex
	token catalogToken
}

func (c *catalogTokenCache) get(fetch func() (catalogToken, error)) (catalogToken, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token.value != "" {
		return c.token, nil
	}
	token, err := fetch()
	if err == nil {
		c.token = token
	}
	return token, err
}

func (c *catalogTokenCache) drop(token catalogToken) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token == token {
		c.token = catalogToken{}
	}
}

// nonceInbox hands the pushed nonce to the request that is waiting for it.
type nonceInbox struct {
	mu     sync.Mutex
	waiter chan string
}

func (n *nonceInbox) open() <-chan string {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.waiter = make(chan string, 1)
	return n.waiter
}

func (n *nonceInbox) close() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.waiter = nil
}

func (n *nonceInbox) deliver(nonce string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.waiter == nil || nonce == "" {
		return
	}
	n.waiter <- nonce
	n.waiter = nil
}

// businessSecretLogger keeps the catalog nonce and token out of the log. whatsmeow has no event for the nonce
// notification, and the receive log is the only place that sees every node, so the nonce is taken from there.
type businessSecretLogger struct {
	waLog.Logger
	inbox *nonceInbox
}

func (l businessSecretLogger) Sub(module string) waLog.Logger {
	return businessSecretLogger{Logger: l.Logger.Sub(module), inbox: l.inbox}
}

func (l businessSecretLogger) Debugf(msg string, args ...interface{}) {
	for _, arg := range args {
		if node := nodeOf(arg); node != nil && l.takeSecret(node) {
			l.Logger.Debugf("<%s> with a catalog secret hidden", node.Tag)
			return
		}
	}
	l.Logger.Debugf(msg, args...)
}

func nodeOf(arg interface{}) *waBinary.Node {
	switch v := arg.(type) {
	case *waBinary.Node:
		return v
	case waBinary.Node:
		return &v
	}
	return nil
}

func (l businessSecretLogger) takeSecret(node *waBinary.Node) bool {
	if _, ok := node.GetOptionalChildByTag("wa_ad_account_nonce"); ok {
		if node.Tag == "notification" {
			l.inbox.deliver(childText(*node, "wa_ad_account_nonce"))
		}
		return true
	}
	if _, ok := node.GetOptionalChildByTag("access_token"); ok {
		return true
	}
	_, ok := node.GetOptionalChildByTag("parameters", "code")
	return ok
}

func childText(n waBinary.Node, tag string) string {
	child, ok := n.GetOptionalChildByTag(tag)
	if !ok {
		return ""
	}
	switch v := child.Content.(type) {
	case []byte:
		return string(v)
	case string:
		return v
	}
	return ""
}

func businessTokenIQ(ctx context.Context, client *whatsmeow.Client, smaxID string, content []waBinary.Node) (*waBinary.Node, error) {
	query := whatsmeow.DangerousInfoQuery{Namespace: "fb:thrift_iq", Type: "get", To: types.ServerJID, SMaxID: smaxID}
	if content != nil {
		query.Content = content
	}
	return client.DangerousInternals().SendIQ(ctx, query)
}

func fetchCatalogToken(ctx context.Context, client *whatsmeow.Client) (catalogToken, error) {
	pushed := catalogNonces.open()
	defer catalogNonces.close()
	resp, err := businessTokenIQ(ctx, client, "118", nil)
	if err != nil {
		return catalogToken{}, fmt.Errorf("catalog token request: %w", err)
	}
	result, _ := resp.GetOptionalChildByTag("result")
	switch status := fmt.Sprint(result.Attrs["status"]); status {
	case "Success":
	case "RecoveryRequired":
		return catalogToken{}, errCatalogRecovery
	default:
		return catalogToken{}, errors.New("unexpected answer to the catalog token request")
	}
	timer := time.NewTimer(catalogNonceTimeout)
	defer timer.Stop()
	select {
	case nonce := <-pushed:
		return exchangeCatalogNonce(ctx, client, nonce)
	case <-timer.C:
		return catalogToken{}, errors.New("WhatsApp did not send the catalog nonce")
	case <-ctx.Done():
		return catalogToken{}, ctx.Err()
	}
}

func exchangeCatalogNonce(ctx context.Context, client *whatsmeow.Client, nonce string) (catalogToken, error) {
	resp, err := businessTokenIQ(ctx, client, "104", []waBinary.Node{{
		Tag: "parameters", Content: []waBinary.Node{{Tag: "code", Content: []byte(nonce)}},
	}})
	if err != nil {
		return catalogToken{}, fmt.Errorf("catalog token exchange: %w", err)
	}
	person, _ := resp.GetOptionalChildByTag("business_person")
	token := catalogToken{value: childText(*resp, "access_token")}
	if id, ok := person.Attrs["id"]; ok {
		token.actorID = fmt.Sprint(id)
	}
	if token.value == "" || token.actorID == "" {
		return catalogToken{}, errors.New("the catalog token answer is incomplete")
	}
	return token, nil
}

// ownerCatalogGraphQL runs one owner operation and renews a refused token once.
func ownerCatalogGraphQL(ctx context.Context, client *whatsmeow.Client, doc string, variables func(catalogToken) map[string]any) (map[string]json.RawMessage, error) {
	device := ""
	if client.Store != nil && client.Store.ID != nil && client.Store.ID.Device > 0 {
		device = strconv.Itoa(int(client.Store.ID.Device))
	}
	for attempt := 0; ; attempt++ {
		token, err := catalogTokens.get(func() (catalogToken, error) { return fetchCatalogToken(ctx, client) })
		if err != nil {
			return nil, err
		}
		data, err := postCatalogGraphQL(ctx, catalogOwnerURL, device, map[string]any{
			"access_token": token.value, "doc_id": doc, "variables": variables(token), "locale": "en_US",
		})
		if !errors.Is(err, errCatalogTokenDenied) {
			return data, err
		}
		catalogTokens.drop(token)
		if attempt > 0 {
			return nil, err
		}
	}
}

type graphQLError struct {
	Message string `json:"message"`
	Code    int    `json:"code"`
}

// graphQLRefusal is an answer in which WhatsApp says why it refused the request.
type graphQLRefusal struct {
	message string
	code    int
}

func (e *graphQLRefusal) Error() string {
	return fmt.Sprintf("WhatsApp refused the catalog request: %s (code %d)", e.message, e.code)
}

func postCatalogGraphQL(ctx context.Context, target, device string, body map[string]any) (map[string]json.RawMessage, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://web.whatsapp.com")
	req.Header.Set("Referer", "https://web.whatsapp.com/")
	if device != "" {
		req.Header.Set("X-WA-Device-ID", device)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("catalog request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxCatalogAnswerSize))
	if err != nil {
		return nil, err
	}
	return parseGraphQLAnswer(resp.StatusCode, raw)
}

func parseGraphQLAnswer(status int, raw []byte) (map[string]json.RawMessage, error) {
	var answer struct {
		Data   map[string]json.RawMessage `json:"data"`
		Errors []graphQLError             `json:"errors"`
		Error  *graphQLError              `json:"error"`
	}
	decodeErr := json.Unmarshal(raw, &answer)
	if answer.Error != nil {
		answer.Errors = append(answer.Errors, *answer.Error)
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return nil, errCatalogTokenDenied
	}
	for _, e := range answer.Errors {
		if e.Code == invalidTokenCode || e.Code == genericFailureCode {
			return nil, fmt.Errorf("%w: %s", errCatalogTokenDenied, e.Message)
		}
	}
	if len(answer.Errors) > 0 {
		return nil, &graphQLRefusal{message: answer.Errors[0].Message, code: answer.Errors[0].Code}
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("catalog request returned status %d", status)
	}
	if decodeErr != nil || answer.Data == nil {
		return nil, errors.New("catalog answer without data")
	}
	return answer.Data, nil
}
