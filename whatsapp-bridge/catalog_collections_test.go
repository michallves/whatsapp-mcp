package main

import (
	"encoding/json"
	"errors"
	"reflect"
	"strconv"
	"testing"

	"go.mau.fi/whatsmeow/types"
)

var collectionOwner = types.NewJID("5585999", types.DefaultUserServer)

func collectionPage(t *testing.T, raw string) graphQLCollectionPage {
	t.Helper()
	page, err := parseCollectionPage(map[string]json.RawMessage{"root": json.RawMessage(raw)}, "root")
	if err != nil {
		t.Fatal(err)
	}
	return page
}

func TestReadCollectionsFollowsPagesAndLongCollections(t *testing.T) {
	long := graphQLCollection{ID: "2", Name: "Natal"}
	if err := json.Unmarshal([]byte(`[{"id":"p"}]`), &long.Products); err != nil {
		t.Fatal(err)
	}
	for len(long.Products) < collectionProductPageSize {
		long.Products = append(long.Products, long.Products[0])
	}
	singleReads := 0
	read := func(request map[string]any, single bool) (graphQLCollectionPage, error) {
		if single {
			if request["id"] != "2" || request["limit"] != strconv.Itoa(collectionProductPageSize) {
				t.Fatalf("single request %+v", request)
			}
			singleReads++
			if request["after"] == nil {
				return collectionPage(t, `{"collection":{"id":"2","products":[{"id":"a"},{"id":"b"}]},"paging":{"after":"x"}}`), nil
			}
			return collectionPage(t, `{"collection":{"id":"2","products":[{"id":"c"}]},"paging":{"after":""}}`), nil
		}
		if request["after"] == nil {
			return collectionPage(t, `{"collections":[{"id":"1","name":"bolsas","status_info":{"status":"APPROVED"},"products":[{"id":"9"}]}],"paging":{"after":"n"}}`), nil
		}
		return graphQLCollectionPage{Collections: []graphQLCollection{long}}, nil
	}
	got, truncated, err := readCollections(collectionOwner, read)
	want := []catalogCollection{
		{ID: "1", Name: "bolsas", Status: "APPROVED", ProductIDs: []string{"9"}},
		{ID: "2", Name: "Natal", ProductIDs: []string{"a", "b", "c"}},
	}
	if err != nil || truncated || singleReads != 2 || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v truncated=%v reads=%d err=%v", got, truncated, singleReads, err)
	}
}

func TestReadCollectionsWithoutAny(t *testing.T) {
	answer := func(code int) ([]catalogCollection, error) {
		got, _, err := readCollections(collectionOwner, func(map[string]any, bool) (graphQLCollectionPage, error) {
			_, err := parseGraphQLAnswer(200, []byte(`{"data":null,"errors":[{"message":"no","code":`+strconv.Itoa(code)+`}]}`))
			return graphQLCollectionPage{}, err
		})
		return got, err
	}
	if got, err := answer(noCollectionsCode); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("no collections must be an empty list, got %+v %v", got, err)
	}
	if _, err := answer(1); err == nil {
		t.Fatal("other refusals are errors")
	}
}

func TestCollectionInput(t *testing.T) {
	created, err := collectionInput(collectionOwner, catalogCollectionRequest{Name: " Natal ", Add: []string{"1"}})
	if err != nil || !reflect.DeepEqual(created, map[string]any{"biz_jid": "5585999@s.whatsapp.net", "name": "Natal", "product_ids": []string{"1"}}) {
		t.Fatalf("create %+v %v", created, err)
	}
	changed, err := collectionInput(collectionOwner, catalogCollectionRequest{ID: "7", Add: []string{"1"}, Remove: []string{"2"}})
	want := map[string]any{
		"biz_jid": "5585999@s.whatsapp.net", "id": "7",
		"add": map[string]any{"ids": []string{"1"}}, "remove": map[string]any{"ids": []string{"2"}},
	}
	if err != nil || !reflect.DeepEqual(changed, want) {
		t.Fatalf("change %+v %v", changed, err)
	}
	for _, bad := range []catalogCollectionRequest{{}, {Name: "Natal"}, {Add: []string{"1"}}, {ID: "7"}} {
		if _, err := collectionInput(collectionOwner, bad); !errors.Is(err, errCatalogInput) {
			t.Fatalf("%+v must be refused, got %v", bad, err)
		}
	}
}

func TestCollectionMovesAndDone(t *testing.T) {
	moves := collectionMoves(collectionOwner, []collectionMove{{ID: "7", From: 2, To: 0}})["move"].([]map[string]any)
	if !reflect.DeepEqual(moves, []map[string]any{{"collection_id": "7", "from_index": 2, "to_index": 0}}) {
		t.Fatalf("moves %+v", moves)
	}
	if err := collectionsDone(map[string]json.RawMessage{"root": json.RawMessage(`{"success":true}`)}, "root"); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{`{"success":false}`, `null`} {
		if collectionsDone(map[string]json.RawMessage{"root": json.RawMessage(raw)}, "root") == nil {
			t.Fatalf("%s is not a success", raw)
		}
	}
}
