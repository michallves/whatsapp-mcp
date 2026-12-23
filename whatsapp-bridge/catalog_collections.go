package main

// Collections of the WhatsApp Business catalog (the titled groups a customer sees above "all items").
//
//   GET  /api/catalog/collections[?view=customer] -> {success, collections: [{id, name, status, product_ids}], truncated}
//   POST /api/catalog/collection          {name, add}                -> {success, collection}   (creates)
//   POST /api/catalog/collection          {id, name?, add?, remove?} -> {success, collection}   (changes only what is given)
//   POST /api/catalog/collections/delete  {ids}                      -> {success}
//   POST /api/catalog/collections/order   {moves: [{id, from, to}]}  -> {success}               (positions from zero, in turn)

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
)

const (
	docPublicCollections      = "29398139243143451"
	docPublicCollection       = "40688642257401415"
	docOwnCollections         = "9687699931342731"
	docOwnCollection          = "9547298772047931"
	docCreateCollection       = "29361942130088470"
	docUpdateCollection       = "24486970300891371"
	docDeleteCollections      = "29970196299234260"
	docReorderCollections     = "9930298893688430"
	collectionPageSize        = 50
	collectionProductPageSize = 50
	noCollectionsCode         = 2498052
)

type catalogCollection struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	Status     string   `json:"status"`
	ProductIDs []string `json:"product_ids"`
}

type catalogCollectionRequest struct {
	ID     string   `json:"id"`
	Name   string   `json:"name"`
	Add    []string `json:"add"`
	Remove []string `json:"remove"`
}

type collectionMove struct {
	ID   string `json:"id"`
	From int    `json:"from"`
	To   int    `json:"to"`
}

type graphQLCollection struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	StatusInfo *struct {
		Status string `json:"status"`
	} `json:"status_info"`
	Products []struct {
		ID string `json:"id"`
	} `json:"products"`
}

type graphQLCollectionPage struct {
	Collections []graphQLCollection `json:"collections"`
	Collection  *graphQLCollection  `json:"collection"`
	Paging      *struct {
		After string `json:"after"`
	} `json:"paging"`
}

func (g graphQLCollection) collection() catalogCollection {
	c := catalogCollection{ID: g.ID, Name: g.Name, ProductIDs: []string{}}
	if g.StatusInfo != nil {
		c.Status = g.StatusInfo.Status
	}
	for _, p := range g.Products {
		c.ProductIDs = append(c.ProductIDs, p.ID)
	}
	return c
}

// collectionReader runs one collections query as the owner or as a customer.
type collectionReader func(request map[string]any, single bool) (graphQLCollectionPage, error)

func parseCollectionPage(data map[string]json.RawMessage, root string) (graphQLCollectionPage, error) {
	var page graphQLCollectionPage
	raw, ok := data[root]
	if !ok || string(raw) == "null" || json.Unmarshal(raw, &page) != nil {
		return page, errors.New("unexpected collections answer from WhatsApp")
	}
	return page, nil
}

func collectionPageVariables(owner types.JID, after string) map[string]any {
	request := map[string]any{"biz_jid": owner.String(), "width": "100", "height": "100"}
	if after != "" {
		request["after"] = after
	}
	return request
}

func pageAfter(page graphQLCollectionPage) string {
	if page.Paging == nil {
		return ""
	}
	return page.Paging.After
}

// readCollections lists every collection with all its products: a full first page is read again to the end.
func readCollections(owner types.JID, read collectionReader) (collections []catalogCollection, truncated bool, err error) {
	collections = []catalogCollection{}
	after := ""
	for page := 0; ; page++ {
		if page == maxCatalogPages {
			return collections, true, nil
		}
		request := collectionPageVariables(owner, after)
		request["collection_limit"], request["item_limit"] = strconv.Itoa(collectionPageSize), strconv.Itoa(collectionProductPageSize)
		answer, err := read(request, false)
		if refusal := (*graphQLRefusal)(nil); errors.As(err, &refusal) && refusal.code == noCollectionsCode {
			return collections, false, nil
		}
		if err != nil {
			return nil, false, err
		}
		for _, found := range answer.Collections {
			collection := found.collection()
			if len(collection.ProductIDs) >= collectionProductPageSize {
				var cut bool
				if collection.ProductIDs, cut, err = readCollectionProducts(owner, collection.ID, read); err != nil {
					return nil, false, err
				}
				truncated = truncated || cut
			}
			collections = append(collections, collection)
		}
		next := pageAfter(answer)
		if next == "" || next == after || len(answer.Collections) == 0 {
			return collections, truncated, nil
		}
		after = next
	}
}

func readCollectionProducts(owner types.JID, id string, read collectionReader) (ids []string, truncated bool, err error) {
	ids = []string{}
	after := ""
	for page := 0; page < maxCatalogPages; page++ {
		request := collectionPageVariables(owner, after)
		request["id"], request["limit"] = id, strconv.Itoa(collectionProductPageSize)
		answer, err := read(request, true)
		if err != nil {
			return nil, false, err
		}
		if answer.Collection == nil {
			return nil, false, errors.New("unexpected collections answer from WhatsApp")
		}
		ids = append(ids, answer.Collection.collection().ProductIDs...)
		next := pageAfter(answer)
		if next == "" || next == after || len(answer.Collection.Products) == 0 {
			return ids, false, nil
		}
		after = next
	}
	return ids, true, nil
}

func collectionVariables(request map[string]any, single bool) map[string]any {
	key := "collections"
	if single {
		key = "collection"
	}
	return map[string]any{"request": map[string]any{key: request}}
}

func readOwnCollections(ctx context.Context, client *whatsmeow.Client) ([]catalogCollection, bool, error) {
	own, err := ownCatalogJID(client)
	if err != nil {
		return nil, false, err
	}
	return readCollections(catalogOwnerID(client, own), func(request map[string]any, single bool) (graphQLCollectionPage, error) {
		doc, root := docOwnCollections, "xfb_whatsapp_catalog_collections"
		if single {
			doc, root = docOwnCollection, "xfb_whatsapp_catalog_collection"
		}
		data, err := ownerCatalogGraphQL(ctx, client, doc, func(catalogToken) map[string]any { return collectionVariables(request, single) })
		if err != nil {
			return graphQLCollectionPage{}, err
		}
		return parseCollectionPage(data, root)
	})
}

// readPublicCollections sees what a customer sees.
func readPublicCollections(ctx context.Context, client *whatsmeow.Client) ([]catalogCollection, bool, error) {
	own, err := ownCatalogJID(client)
	if err != nil {
		return nil, false, err
	}
	return readCollections(own, func(request map[string]any, single bool) (graphQLCollectionPage, error) {
		doc, root := docPublicCollections, "xwa_product_catalog_get_collections"
		if single {
			doc, root = docPublicCollection, "xwa_product_catalog_get_single_collection"
		}
		data, err := postCatalogGraphQL(ctx, flowCatalogURL, "", map[string]any{
			"access_token": flowCatalogAccessToken, "doc_id": doc, "lang": "en_US", "variables": collectionVariables(request, single),
		})
		if err != nil {
			return graphQLCollectionPage{}, err
		}
		return parseCollectionPage(data, root)
	})
}

func collectionInput(owner types.JID, req catalogCollectionRequest) (map[string]any, error) {
	input := map[string]any{"biz_jid": owner.String()}
	name := strings.TrimSpace(req.Name)
	if name != "" {
		input["name"] = name
	}
	if req.ID == "" {
		if name == "" || len(req.Add) == 0 || len(req.Remove) > 0 {
			return nil, fmt.Errorf("%w: a new collection needs a name and products", errCatalogInput)
		}
		input["product_ids"] = req.Add
		return input, nil
	}
	input["id"] = req.ID
	if len(req.Add) > 0 {
		input["add"] = map[string]any{"ids": req.Add}
	}
	if len(req.Remove) > 0 {
		input["remove"] = map[string]any{"ids": req.Remove}
	}
	if len(input) == 2 {
		return nil, fmt.Errorf("%w: nothing to change in the collection", errCatalogInput)
	}
	return input, nil
}

// changeCollections runs one collection change of the connected account, one at a time.
func changeCollections(ctx context.Context, client *whatsmeow.Client, doc string, input func(owner types.JID) (map[string]any, error)) (map[string]json.RawMessage, error) {
	catalogMu.Lock()
	defer catalogMu.Unlock()
	own, err := ownCatalogJID(client)
	if err != nil {
		return nil, err
	}
	values, err := input(catalogOwnerID(client, own))
	if err != nil {
		return nil, err
	}
	return ownerCatalogGraphQL(ctx, client, doc, func(catalogToken) map[string]any { return map[string]any{"input": values} })
}

func saveCatalogCollection(ctx context.Context, client *whatsmeow.Client, req catalogCollectionRequest) (catalogCollection, error) {
	doc, root := docCreateCollection, "xfb_whatsapp_catalog_create_collection"
	if req.ID != "" {
		doc, root = docUpdateCollection, "xfb_whatsapp_catalog_update_collection"
	}
	data, err := changeCollections(ctx, client, doc, func(owner types.JID) (map[string]any, error) {
		input, err := collectionInput(owner, req)
		return map[string]any{"collection": input}, err
	})
	if err != nil {
		return catalogCollection{}, err
	}
	page, err := parseCollectionPage(data, root)
	if err != nil || page.Collection == nil || page.Collection.ID == "" {
		return catalogCollection{}, errors.New("WhatsApp did not return the saved collection")
	}
	return page.Collection.collection(), nil
}

func deleteCatalogCollections(ctx context.Context, client *whatsmeow.Client, ids []string) error {
	data, err := changeCollections(ctx, client, docDeleteCollections, func(owner types.JID) (map[string]any, error) {
		return map[string]any{"collections": map[string]any{"collection_ids": ids, "biz_jid": owner.String()}}, nil
	})
	if err != nil {
		return err
	}
	return collectionsDone(data, "xfb_whatsapp_catalog_delete_collections")
}

func orderCatalogCollections(ctx context.Context, client *whatsmeow.Client, moves []collectionMove) error {
	data, err := changeCollections(ctx, client, docReorderCollections, func(owner types.JID) (map[string]any, error) {
		return collectionMoves(owner, moves), nil
	})
	if err != nil {
		return err
	}
	return collectionsDone(data, "xfb_whatsapp_catalog_update_collection_list")
}

func collectionMoves(owner types.JID, moves []collectionMove) map[string]any {
	list := []map[string]any{}
	for _, m := range moves {
		list = append(list, map[string]any{"collection_id": m.ID, "from_index": m.From, "to_index": m.To})
	}
	return map[string]any{"biz_jid": owner.String(), "move": list}
}

func collectionsDone(data map[string]json.RawMessage, root string) error {
	var answer struct {
		Success bool `json:"success"`
	}
	if err := json.Unmarshal(data[root], &answer); err != nil || !answer.Success {
		return errors.New("WhatsApp did not accept the collection change")
	}
	return nil
}

func registerCollectionEndpoints(mux *http.ServeMux, auth func(http.HandlerFunc) http.HandlerFunc, client *whatsmeow.Client) {
	mux.HandleFunc("/api/catalog/collections", auth(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), catalogTimeout)
		defer cancel()
		read := readOwnCollections
		if r.URL.Query().Get("view") == "customer" {
			read = readPublicCollections
		}
		collections, truncated, err := read(ctx, client)
		if err != nil {
			writeCatalogError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"success": true, "collections": collections, "truncated": truncated})
	}))

	mux.HandleFunc("/api/catalog/collection", auth(func(w http.ResponseWriter, r *http.Request) {
		var req catalogCollectionRequest
		if !decodeCatalogRequest(w, r, &req) {
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), catalogTimeout)
		defer cancel()
		collection, err := saveCatalogCollection(ctx, client, req)
		if err != nil {
			writeCatalogError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"success": true, "collection": collection})
	}))

	mux.HandleFunc("/api/catalog/collections/delete", auth(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			IDs []string `json:"ids"`
		}
		if !decodeCatalogRequest(w, r, &req) {
			return
		}
		answerCollectionChange(w, r, len(req.IDs), func(ctx context.Context) error {
			return deleteCatalogCollections(ctx, client, req.IDs)
		})
	}))

	mux.HandleFunc("/api/catalog/collections/order", auth(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Moves []collectionMove `json:"moves"`
		}
		if !decodeCatalogRequest(w, r, &req) {
			return
		}
		answerCollectionChange(w, r, len(req.Moves), func(ctx context.Context) error {
			return orderCatalogCollections(ctx, client, req.Moves)
		})
	}))
}

func answerCollectionChange(w http.ResponseWriter, r *http.Request, given int, change func(ctx context.Context) error) {
	if given == 0 {
		writeJSON(w, http.StatusBadRequest, richSendResult{Message: "collections are required"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), catalogTimeout)
	defer cancel()
	if err := change(ctx); err != nil {
		writeCatalogError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"success": true})
}
