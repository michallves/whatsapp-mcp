package main

// WhatsApp Business catalog.
//
//   GET  /api/catalog[?jid=|?view=customer] -> {success, products, truncated}
//        (default: own, with hidden products; jid: another business; view=customer: own as customers see it)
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
	"go.mau.fi/whatsmeow/types"
)

const (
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
	ID            string         `json:"id"`
	Name          string         `json:"name"`
	Description   string         `json:"description"`
	Price1000     int64          `json:"price1000"`
	SalePrice1000 int64          `json:"sale_price1000,omitempty"`
	Currency      string         `json:"currency"`
	RetailerID    string         `json:"retailer_id"`
	URL           string         `json:"url"`
	Hidden        bool           `json:"hidden"`
	Status        string         `json:"status"`
	Images        []catalogImage `json:"images"`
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

type graphQLCatalogProduct struct {
	ID          string `json:"id"`
	RetailerID  string `json:"retailer_id"`
	IsHidden    any    `json:"is_hidden"`
	Name        string `json:"name"`
	Description string `json:"description"`
	URL         string `json:"url"`
	Currency    string `json:"currency"`
	Price       any    `json:"price"`
	SalePrice   *struct {
		Price any `json:"price"`
	} `json:"sale_price"`
	StatusInfo *struct {
		Status string `json:"status"`
	} `json:"status_info"`
	Media *struct {
		Images []struct {
			Original  string `json:"original_image_url"`
			Requested string `json:"request_image_url"`
		} `json:"images"`
	} `json:"media"`
}

type graphQLCatalogPage struct {
	Catalog *struct {
		Products []graphQLCatalogProduct `json:"products"`
		Paging   *struct {
			After string `json:"after"`
		} `json:"paging"`
	} `json:"product_catalog"`
}

func thousandths(value any) int64 {
	if value == nil {
		return 0
	}
	n, _ := strconv.ParseInt(fmt.Sprint(value), 10, 64)
	return n
}

func (g graphQLCatalogProduct) product() catalogProduct {
	p := catalogProduct{
		ID: g.ID, Name: g.Name, Description: g.Description, Price1000: thousandths(g.Price), Currency: g.Currency,
		RetailerID: g.RetailerID, URL: g.URL, Hidden: fmt.Sprint(g.IsHidden) == "true", Images: []catalogImage{},
	}
	if g.SalePrice != nil {
		p.SalePrice1000 = thousandths(g.SalePrice.Price)
	}
	if g.StatusInfo != nil {
		p.Status = g.StatusInfo.Status
	}
	if g.Media != nil {
		for _, image := range g.Media.Images {
			link := image.Original
			if link == "" {
				link = image.Requested
			}
			if link != "" {
				p.Images = append(p.Images, catalogImage{URL: link})
			}
		}
	}
	return p
}

func parseCatalogPage(data map[string]json.RawMessage, root string) (products []catalogProduct, next string, err error) {
	var page graphQLCatalogPage
	raw, ok := data[root]
	if !ok || string(raw) == "null" {
		return nil, "", errors.New("unexpected catalog answer from WhatsApp")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&page); err != nil {
		return nil, "", errors.New("unexpected catalog answer from WhatsApp")
	}
	if page.Catalog == nil {
		return nil, "", nil
	}
	for _, p := range page.Catalog.Products {
		products = append(products, p.product())
	}
	if page.Catalog.Paging != nil {
		next = page.Catalog.Paging.After
	}
	return products, next, nil
}

func catalogPageVariables(jid types.JID, after string, owner bool) map[string]any {
	catalog := map[string]any{
		"jid": jid.String(), "allow_shop_source": "ALLOWSHOPSOURCE_TRUE",
		"width": "100", "height": "100", "limit": strconv.Itoa(catalogPageSize),
		"variant_thumbnail_width": nil, "variant_thumbnail_height": nil,
	}
	if after != "" {
		catalog["after"] = after
	}
	request := map[string]any{"product_catalog": catalog}
	if owner {
		catalog["allow_shop_source"] = true
		catalog["belongs_to"] = map[string]any{}
		request["platform"] = "WEB"
	}
	return map[string]any{"request": request}
}

func catalogProductInfo(p catalogProduct) map[string]any {
	images := []map[string]string{}
	for _, image := range p.Images {
		images = append(images, map[string]string{"url": image.URL})
	}
	info := map[string]any{"name": p.Name, "media": map[string]any{"image": images}, "is_hidden": p.Hidden}
	for key, value := range map[string]string{"description": p.Description, "url": p.URL, "retailer_id": p.RetailerID} {
		if value != "" {
			info[key] = value
		}
	}
	if p.Price1000 > 0 {
		info["price"], info["currency"] = strconv.FormatInt(p.Price1000, 10), p.Currency
	}
	return info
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

func ownCatalogJID(client *whatsmeow.Client) (types.JID, error) {
	if client.Store == nil || client.Store.ID == nil || !isBusinessPlatform(client.Store.Platform) {
		return types.EmptyJID, errNoCatalogAccount
	}
	return client.Store.ID.ToNonAD(), nil
}

// catalogOwnerID is how WhatsApp names the account in catalog changes: the private id when the session has one.
func catalogOwnerID(client *whatsmeow.Client, phone types.JID) types.JID {
	if client.Store.LID.IsEmpty() {
		return phone
	}
	return client.Store.LID.ToNonAD()
}

type catalogPageReader func(after string) (map[string]json.RawMessage, error)

func readCatalogPages(root string, read catalogPageReader) (products []catalogProduct, truncated bool, err error) {
	products = []catalogProduct{}
	after := ""
	for page := 0; page < maxCatalogPages; page++ {
		data, err := read(after)
		if err != nil {
			return nil, false, err
		}
		found, next, err := parseCatalogPage(data, root)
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

// readPublicCatalog sees what a customer sees: hidden and refused products stay out.
func readPublicCatalog(ctx context.Context, jid types.JID) ([]catalogProduct, bool, error) {
	return readCatalogPages("xwa_product_catalog_get_product_catalog", func(after string) (map[string]json.RawMessage, error) {
		return postCatalogGraphQL(ctx, flowCatalogURL, "", map[string]any{
			"access_token": flowCatalogAccessToken, "doc_id": docPublicCatalog, "lang": "en_US",
			"variables": catalogPageVariables(jid, after, false),
		})
	})
}

func readOwnCatalog(ctx context.Context, client *whatsmeow.Client) ([]catalogProduct, bool, error) {
	own, err := ownCatalogJID(client)
	if err != nil {
		return nil, false, err
	}
	return readCatalogPages("xfb_whatsapp_catalog", func(after string) (map[string]json.RawMessage, error) {
		return ownerCatalogGraphQL(ctx, client, docOwnCatalog, func(catalogToken) map[string]any {
			return catalogPageVariables(own, after, true)
		})
	})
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
	current, doc, root := catalogProduct{}, docAddProduct, "xfb_whatsapp_catalog_add_product"
	if req.ID != "" {
		doc, root = docEditProduct, "xfb_whatsapp_catalog_edit_product"
		products, _, err := readOwnCatalog(ctx, client)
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
	input := map[string]any{"biz_jid": catalogOwnerID(client, own).String(), "width": 100, "height": 100, "product_info": catalogProductInfo(product)}
	if req.ID != "" {
		input["product_id"] = req.ID
	}
	data, err := ownerCatalogGraphQL(ctx, client, doc, func(token catalogToken) map[string]any {
		return map[string]any{"input": map[string]any{"product": input, "actor_id": token.actorID}}
	})
	if err != nil {
		return catalogProduct{}, err
	}
	return savedCatalogProduct(data, root)
}

func savedCatalogProduct(data map[string]json.RawMessage, root string) (catalogProduct, error) {
	var answer struct {
		Product *graphQLCatalogProduct `json:"product"`
	}
	if err := json.Unmarshal(data[root], &answer); err != nil || answer.Product == nil || answer.Product.ID == "" {
		return catalogProduct{}, errors.New("WhatsApp did not return the saved product")
	}
	return answer.Product.product(), nil
}

func deleteCatalogProducts(ctx context.Context, client *whatsmeow.Client, ids []string) (int, error) {
	catalogMu.Lock()
	defer catalogMu.Unlock()
	own, err := ownCatalogJID(client)
	if err != nil {
		return 0, err
	}
	data, err := ownerCatalogGraphQL(ctx, client, docDeleteProduct, func(token catalogToken) map[string]any {
		return map[string]any{"input": map[string]any{"biz_jid": catalogOwnerID(client, own).String(), "product_ids": ids, "actor_id": token.actorID}}
	})
	if err != nil {
		return 0, err
	}
	var answer struct {
		Deleted *int `json:"deleted_count"`
	}
	if err := json.Unmarshal(data["xfb_whatsapp_catalog_delete_product"], &answer); err != nil || answer.Deleted == nil {
		return 0, errors.New("unexpected delete answer from WhatsApp")
	}
	return *answer.Deleted, nil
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
		var products []catalogProduct
		var truncated bool
		var err error
		query := r.URL.Query()
		if raw := strings.TrimSpace(query.Get("jid")); raw != "" {
			var jid types.JID
			if jid, err = resolveRecipientJID(client, raw); err == nil {
				products, truncated, err = readPublicCatalog(ctx, jid.ToNonAD())
			}
		} else if query.Get("view") == "customer" {
			var own types.JID
			if own, err = ownCatalogJID(client); err == nil {
				products, truncated, err = readPublicCatalog(ctx, own)
			}
		} else {
			products, truncated, err = readOwnCatalog(ctx, client)
		}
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
