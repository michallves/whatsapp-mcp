package main

// WhatsApp Business catalog.
//
//   GET  /api/catalog[?jid=]        -> {success, products, truncated}   (jid: another business; default: own)
//   POST /api/catalog/product       {id?, name, description, price1000, currency, retailer_id, url, hidden, images}
//                                   -> {success, product}               (with id: only the given fields change)
//   POST /api/catalog/delete        {ids}                               -> {success, deleted}

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/types"
)

const (
	catalogNamespace    = "w:biz:catalog"
	catalogPageSize     = 50
	maxCatalogPages     = 20
	maxCatalogImages    = 10
	maxCatalogImageSize = 8 << 20
	maxCatalogBodySize  = 64 << 20
	catalogTimeout      = 90 * time.Second
	catalogUploadPath   = "/product/image"
	catalogMediaHost    = "https://mmg.whatsapp.net"
)

var (
	errNoCatalogAccount = errors.New("the catalog needs a WhatsApp Business account")
	errCatalogNotFound  = errors.New("product not found in the catalog")
	errCatalogInput     = errors.New("invalid product")
	// catalogMu serializes catalog changes, because an edit first reads the current product.
	catalogMu sync.Mutex
)

type catalogImage struct {
	URL    string `json:"url,omitempty"`
	Base64 string `json:"base64,omitempty"`
}

type catalogProduct struct {
	ID          string         `json:"id"`
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Price1000   int64          `json:"price1000"`
	Currency    string         `json:"currency"`
	RetailerID  string         `json:"retailer_id"`
	URL         string         `json:"url"`
	Hidden      bool           `json:"hidden"`
	Status      string         `json:"status"`
	Images      []catalogImage `json:"images"`
}

type catalogProductRequest struct {
	ID          string          `json:"id"`
	Name        *string         `json:"name"`
	Description *string         `json:"description"`
	Price1000   *int64          `json:"price1000"`
	Currency    *string         `json:"currency"`
	RetailerID  *string         `json:"retailer_id"`
	URL         *string         `json:"url"`
	Hidden      *bool           `json:"hidden"`
	Images      *[]catalogImage `json:"images"`
}

func textNode(tag, value string) waBinary.Node {
	return waBinary.Node{Tag: tag, Content: []byte(value)}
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

func parseCatalogProduct(n waBinary.Node) catalogProduct {
	price, _ := strconv.ParseInt(childText(n, "price"), 10, 64)
	p := catalogProduct{
		ID: childText(n, "id"), Name: childText(n, "name"), Description: childText(n, "description"),
		Price1000: price, Currency: childText(n, "currency"), RetailerID: childText(n, "retailer_id"),
		URL: childText(n, "url"), Hidden: fmt.Sprint(n.Attrs["is_hidden"]) == "true", Images: []catalogImage{},
	}
	if status, ok := n.GetOptionalChildByTag("status_info"); ok {
		p.Status = childText(status, "status")
	}
	if media, ok := n.GetOptionalChildByTag("media"); ok {
		for _, image := range media.GetChildrenByTag("image") {
			link := childText(image, "original_image_url")
			if link == "" {
				link = childText(image, "request_image_url")
			}
			if link != "" {
				p.Images = append(p.Images, catalogImage{URL: link})
			}
		}
	}
	return p
}

func parseCatalogPage(resp *waBinary.Node) (products []catalogProduct, next string, err error) {
	catalog, ok := resp.GetOptionalChildByTag("product_catalog")
	if !ok {
		return nil, "", errors.New("unexpected catalog answer from WhatsApp")
	}
	for _, n := range catalog.GetChildrenByTag("product") {
		products = append(products, parseCatalogProduct(n))
	}
	if paging, ok := catalog.GetOptionalChildByTag("paging"); ok {
		next = childText(paging, "after")
	}
	return products, next, nil
}

func catalogPageNode(jid types.JID, after string) waBinary.Node {
	content := []waBinary.Node{
		textNode("limit", strconv.Itoa(catalogPageSize)), textNode("width", "100"), textNode("height", "100"),
	}
	if after != "" {
		content = append(content, textNode("after", after))
	}
	return waBinary.Node{
		Tag:     "product_catalog",
		Attrs:   waBinary.Attrs{"jid": jid, "allow_shop_source": "true"},
		Content: content,
	}
}

func catalogProductNode(p catalogProduct) waBinary.Node {
	content := []waBinary.Node{}
	if p.ID != "" {
		content = append(content, textNode("id", p.ID))
	}
	content = append(content, textNode("name", p.Name), textNode("description", p.Description))
	if p.RetailerID != "" {
		content = append(content, textNode("retailer_id", p.RetailerID))
	}
	if p.URL != "" {
		content = append(content, textNode("url", p.URL))
	}
	images := []waBinary.Node{}
	for _, image := range p.Images {
		images = append(images, waBinary.Node{Tag: "image", Content: []waBinary.Node{textNode("url", image.URL)}})
	}
	content = append(content, waBinary.Node{Tag: "media", Content: images})
	if p.Price1000 > 0 {
		content = append(content, textNode("price", strconv.FormatInt(p.Price1000, 10)), textNode("currency", p.Currency))
	}
	return waBinary.Node{
		Tag:     "product",
		Attrs:   waBinary.Attrs{"is_hidden": strconv.FormatBool(p.Hidden)},
		Content: content,
	}
}

func mergeCatalogProduct(current catalogProduct, req catalogProductRequest) (catalogProduct, error) {
	p := current
	setText := func(target *string, value *string) {
		if value != nil {
			*target = strings.TrimSpace(*value)
		}
	}
	setText(&p.Name, req.Name)
	setText(&p.Description, req.Description)
	setText(&p.Currency, req.Currency)
	setText(&p.RetailerID, req.RetailerID)
	setText(&p.URL, req.URL)
	if req.Price1000 != nil {
		p.Price1000 = *req.Price1000
	}
	if req.Hidden != nil {
		p.Hidden = *req.Hidden
	}
	if req.Images != nil {
		p.Images = *req.Images
	}
	if p.Currency == "" {
		p.Currency = "BRL"
	}
	switch {
	case p.Name == "":
		return p, fmt.Errorf("%w: name is required", errCatalogInput)
	case p.Price1000 < 0:
		return p, fmt.Errorf("%w: price cannot be negative", errCatalogInput)
	case len(p.Images) < 1 || len(p.Images) > maxCatalogImages:
		return p, fmt.Errorf("%w: 1 to %d images are required", errCatalogInput, maxCatalogImages)
	}
	return p, nil
}

func isWhatsAppMediaURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.User == nil && strings.HasSuffix(u.Hostname(), ".whatsapp.net")
}

func decodeCatalogImage(image catalogImage) ([]byte, error) {
	data, err := base64.StdEncoding.DecodeString(image.Base64)
	if err != nil || len(data) == 0 || len(data) > maxCatalogImageSize {
		return nil, fmt.Errorf("%w: image is empty, broken or too large", errCatalogInput)
	}
	if http.DetectContentType(data) != "image/jpeg" {
		return nil, fmt.Errorf("%w: image must be JPEG", errCatalogInput)
	}
	return data, nil
}

func catalogUploadURL(host, auth string, data []byte) string {
	sum := sha256.Sum256(data)
	token := base64.RawURLEncoding.EncodeToString(sum[:])
	u := url.URL{
		Scheme: "https", Host: host, Path: catalogUploadPath + "/" + token,
		RawQuery: url.Values{"auth": {auth}, "token": {token}}.Encode(),
	}
	return u.String()
}

func uploadCatalogImage(ctx context.Context, client *whatsmeow.Client, data []byte) (string, error) {
	conn, err := client.DangerousInternals().RefreshMediaConn(ctx, false)
	if err != nil {
		return "", err
	}
	lastErr := errors.New("no media host")
	for _, host := range conn.Hosts {
		link, err := postCatalogImage(ctx, catalogUploadURL(host.Hostname, conn.Auth, data), data)
		if err == nil {
			return link, nil
		}
		lastErr = err
	}
	return "", fmt.Errorf("image upload failed: %w", lastErr)
}

func postCatalogImage(ctx context.Context, target string, data []byte) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(data))
	if err != nil {
		return "", errors.New("invalid upload address")
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Origin", "https://web.whatsapp.com")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		// The address carries the upload token, so it stays out of the message.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("status %d", resp.StatusCode)
	}
	var out struct {
		DirectPath string `json:"direct_path"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", err
	}
	if !strings.HasPrefix(out.DirectPath, "/") {
		return "", errors.New("answer without the image path")
	}
	return catalogMediaHost + out.DirectPath, nil
}

func catalogIQ(ctx context.Context, client *whatsmeow.Client, kind whatsmeow.DangerousInfoQueryType, content waBinary.Node) (*waBinary.Node, error) {
	return client.DangerousInternals().SendIQ(ctx, whatsmeow.DangerousInfoQuery{
		Namespace: catalogNamespace, Type: kind, To: types.ServerJID, Content: []waBinary.Node{content},
	})
}

func ownCatalogJID(client *whatsmeow.Client) (types.JID, error) {
	if client.Store == nil || client.Store.ID == nil || !isBusinessPlatform(client.Store.Platform) {
		return types.EmptyJID, errNoCatalogAccount
	}
	return client.Store.ID.ToNonAD(), nil
}

func readCatalog(ctx context.Context, client *whatsmeow.Client, jid types.JID) (products []catalogProduct, truncated bool, err error) {
	products = []catalogProduct{}
	after := ""
	for page := 0; page < maxCatalogPages; page++ {
		resp, err := catalogIQ(ctx, client, "get", catalogPageNode(jid, after))
		if err != nil {
			return nil, false, err
		}
		found, next, err := parseCatalogPage(resp)
		if err != nil {
			return nil, false, err
		}
		products = append(products, found...)
		if next == "" || next == after || len(found) == 0 {
			return products, false, nil
		}
		after = next
	}
	return products, true, nil
}

func resolveCatalogImages(ctx context.Context, client *whatsmeow.Client, given []catalogImage) ([]catalogImage, error) {
	images := make([]catalogImage, len(given))
	for i, image := range given {
		if image.URL != "" {
			if !isWhatsAppMediaURL(image.URL) {
				return nil, fmt.Errorf("%w: only WhatsApp image links are accepted", errCatalogInput)
			}
			images[i] = catalogImage{URL: image.URL}
			continue
		}
		data, err := decodeCatalogImage(image)
		if err != nil {
			return nil, err
		}
		link, err := uploadCatalogImage(ctx, client, data)
		if err != nil {
			return nil, err
		}
		images[i] = catalogImage{URL: link}
	}
	return images, nil
}

func saveCatalogProduct(ctx context.Context, client *whatsmeow.Client, req catalogProductRequest) (catalogProduct, error) {
	catalogMu.Lock()
	defer catalogMu.Unlock()
	own, err := ownCatalogJID(client)
	if err != nil {
		return catalogProduct{}, err
	}
	current, action := catalogProduct{}, "product_catalog_add"
	if req.ID != "" {
		action = "product_catalog_edit"
		products, _, err := readCatalog(ctx, client, own)
		if err != nil {
			return catalogProduct{}, err
		}
		for _, p := range products {
			if p.ID == req.ID {
				current = p
			}
		}
		if current.ID == "" {
			return catalogProduct{}, errCatalogNotFound
		}
	}
	product, err := mergeCatalogProduct(current, req)
	if err != nil {
		return catalogProduct{}, err
	}
	if product.Images, err = resolveCatalogImages(ctx, client, product.Images); err != nil {
		return catalogProduct{}, err
	}
	resp, err := catalogIQ(ctx, client, "set", waBinary.Node{
		Tag: action, Attrs: waBinary.Attrs{"v": "1"},
		Content: []waBinary.Node{catalogProductNode(product), textNode("width", "100"), textNode("height", "100")},
	})
	if err != nil {
		return catalogProduct{}, err
	}
	answer, ok := resp.GetOptionalChildByTag(action, "product")
	if !ok {
		return catalogProduct{}, errors.New("WhatsApp did not return the saved product")
	}
	return parseCatalogProduct(answer), nil
}

func catalogDeleteNode(ids []string) waBinary.Node {
	products := []waBinary.Node{}
	for _, id := range ids {
		products = append(products, waBinary.Node{Tag: "product", Content: []waBinary.Node{textNode("id", id)}})
	}
	return waBinary.Node{Tag: "product_catalog_delete", Attrs: waBinary.Attrs{"v": "1"}, Content: products}
}

func deleteCatalogProducts(ctx context.Context, client *whatsmeow.Client, ids []string) (int, error) {
	catalogMu.Lock()
	defer catalogMu.Unlock()
	if _, err := ownCatalogJID(client); err != nil {
		return 0, err
	}
	resp, err := catalogIQ(ctx, client, "set", catalogDeleteNode(ids))
	if err != nil {
		return 0, err
	}
	answer, ok := resp.GetOptionalChildByTag("product_catalog_delete")
	if !ok {
		return 0, errors.New("unexpected delete answer from WhatsApp")
	}
	deleted, _ := strconv.Atoi(fmt.Sprint(answer.Attrs["deleted_count"]))
	return deleted, nil
}

func writeCatalogError(w http.ResponseWriter, err error) {
	status := http.StatusBadGateway
	switch {
	case errors.Is(err, errNoCatalogAccount):
		status = http.StatusConflict
	case errors.Is(err, errCatalogNotFound):
		status = http.StatusNotFound
	case errors.Is(err, errCatalogInput):
		status = http.StatusBadRequest
	}
	writeJSON(w, status, richSendResult{Message: err.Error()})
}

func decodeCatalogRequest(w http.ResponseWriter, r *http.Request, target interface{}) bool {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return false
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxCatalogBodySize)).Decode(target); err != nil {
		writeJSON(w, http.StatusBadRequest, richSendResult{Message: "invalid request"})
		return false
	}
	return true
}

func registerCatalogEndpoints(mux *http.ServeMux, auth func(http.HandlerFunc) http.HandlerFunc, client *whatsmeow.Client) {
	mux.HandleFunc("/api/catalog", auth(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), catalogTimeout)
		defer cancel()
		var jid types.JID
		var err error
		if raw := strings.TrimSpace(r.URL.Query().Get("jid")); raw != "" {
			jid, err = resolveRecipientJID(client, raw)
			jid = jid.ToNonAD()
		} else {
			jid, err = ownCatalogJID(client)
		}
		if err != nil {
			writeCatalogError(w, err)
			return
		}
		products, truncated, err := readCatalog(ctx, client, jid)
		if err != nil {
			writeCatalogError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"success": true, "products": products, "truncated": truncated})
	}))

	mux.HandleFunc("/api/catalog/product", auth(func(w http.ResponseWriter, r *http.Request) {
		var req catalogProductRequest
		if !decodeCatalogRequest(w, r, &req) {
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), catalogTimeout)
		defer cancel()
		product, err := saveCatalogProduct(ctx, client, req)
		if err != nil {
			writeCatalogError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"success": true, "product": product})
	}))

	mux.HandleFunc("/api/catalog/delete", auth(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			IDs []string `json:"ids"`
		}
		if !decodeCatalogRequest(w, r, &req) {
			return
		}
		if len(req.IDs) == 0 {
			writeJSON(w, http.StatusBadRequest, richSendResult{Message: "ids are required"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), catalogTimeout)
		defer cancel()
		deleted, err := deleteCatalogProducts(ctx, client, req.IDs)
		if err != nil {
			writeCatalogError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"success": true, "deleted": deleted})
	}))
}
