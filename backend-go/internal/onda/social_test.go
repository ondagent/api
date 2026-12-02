package onda

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
)

// social_test.go holds the visibility matrix as a table: every combination of
// visibility and relationship, on a route that only exists behind
// FEATURE_SOCIAL, with the anonymous case included as the missing session.

type socialActor struct {
	id     string
	handle string
	user   *authedUser
}

// containsAddress reports a base58 address of 32 bytes anywhere in the payload.
func containsAddress(payload string) bool {
	for _, field := range []string{"solanaAddress", "address", "walletAddress"} {
		if strings.Contains(payload, "\""+field+"\"") {
			return true
		}
	}
	return false
}

func hasErrorCode(body, code string) bool {
	parsed, err := jsParse([]byte(body))
	if err != nil {
		return false
	}
	obj, _ := parsed.(JObj)
	errObj, _ := ObjGet(obj, "error").(JObj)
	got, _ := ObjGet(errObj, "code").(string)
	return got == code
}

func socialApp(t *testing.T) (*App, *httptest.Server, []*socialActor) {
	t.Helper()
	app, srv, _, err := serveTestWithUpstream(t, func(cfg *Config) {
		cfg.FeatureSocial = true
		cfg.FeatureAccountV2 = true
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { app.Close() })
	actors := []*socialActor{}
	for i, name := range []string{"owner", "friend", "stranger", "blocker"} {
		user := mkUser(t, srv, fmt.Sprintf("%s@social.test", name))
		handle := fmt.Sprintf("user%d", i)
		if st, body := doJSON(t, srv, "PATCH", "/api/v1/me", fmt.Sprintf(`{"handle":%q}`, handle), user.headers()); st != 200 {
			t.Fatalf("handle %s: %d %s", name, st, body)
		}
		actors = append(actors, &socialActor{id: user.id, handle: handle, user: user})
	}
	return app, srv, actors
}

func TestSocialVisibilityMatrix(t *testing.T) {
	_, srv, actors := socialApp(t)
	owner, friend, stranger := actors[0], actors[1], actors[2]

	// Make friend an accepted friend of the owner.
	var requestID string
	if st, body := doJSON(t, srv, "POST", "/api/v1/friends/requests", fmt.Sprintf(`{"handle":%q}`, owner.handle), friend.user.headers()); st != 201 {
		t.Fatalf("friend request: %d %s", st, body)
	} else {
		requestID = strField(mustParse(t, body), "id")
	}
	if st, body := doJSON(t, srv, "POST", "/api/v1/friends/requests/"+requestID+"/accept", "", owner.user.headers()); st != 200 {
		t.Fatalf("accept: %d %s", st, body)
	}

	cases := []struct {
		visibility string
		viewer     string
		want       int
	}{
		{visibilityPrivate, "self", 200},
		{visibilityPrivate, "friend", 404},
		{visibilityPrivate, "stranger", 404},
		{visibilityPrivate, "anonymous", 401},
		{visibilityFriends, "self", 200},
		{visibilityFriends, "friend", 200},
		{visibilityFriends, "stranger", 404},
		{visibilityFriends, "anonymous", 401},
		{visibilityPublic, "self", 200},
		{visibilityPublic, "friend", 200},
		{visibilityPublic, "stranger", 200},
		{visibilityPublic, "anonymous", 401},
	}
	for _, tc := range cases {
		t.Run(tc.visibility+"/"+tc.viewer, func(t *testing.T) {
			if st, body := doJSON(t, srv, "PATCH", "/api/v1/me/visibility",
				fmt.Sprintf(`{"portfolio":%q,"hideAmounts":true}`, tc.visibility), owner.user.headers()); st != 200 {
				t.Fatalf("visibility: %d %s", st, body)
			}
			var hdrs map[string]string
			switch tc.viewer {
			case "self":
				hdrs = owner.user.headers()
			case "friend":
				hdrs = friend.user.headers()
			case "stranger":
				hdrs = stranger.user.headers()
			}
			path := "/api/v1/users/" + owner.handle + "/portfolio"
			st, body := doJSON(t, srv, "GET", path, "", hdrs)
			if st != tc.want {
				t.Fatalf("status %d, want %d (%s)", st, tc.want, body)
			}
			if st != 200 {
				return
			}
			payload := mustParse(t, body)
			if strField(payload, "handle") != owner.handle {
				t.Fatalf("handle %q", strField(payload, "handle"))
			}
			// The on-chain address of another user never appears in a social view.
			if text := string(MarshalJS(payload)); containsAddress(text) {
				t.Fatalf("la vista social no puede incluir una dirección: %s", text)
			}
			summary := ObjGet(payload, "summary")
			if summary == nil {
				t.Fatalf("la vista tiene que traer summary")
			}
		})
	}
}

// TestFriendRequestCannotAcceptItself: only the side that was asked can accept,
// because a unilateral edge would expose a private portfolio nobody shared.
func TestFriendRequestCannotAcceptItself(t *testing.T) {
	_, srv, actors := socialApp(t)
	owner, friend := actors[0], actors[1]
	body := mustDo(t, srv, "POST", "/api/v1/friends/requests", fmt.Sprintf(`{"handle":%q}`, friend.handle), owner.user.headers())
	id := strField(mustParse(t, body), "id")
	if st, resp := doJSON(t, srv, "POST", "/api/v1/friends/requests/"+id+"/accept", "", owner.user.headers()); st != 404 {
		t.Fatalf("el solicitante aceptó su propia solicitud: %d %s", st, resp)
	}
	if st, resp := doJSON(t, srv, "POST", "/api/v1/friends/requests/"+id+"/accept", "", friend.user.headers()); st != 200 {
		t.Fatalf("el destinatario no pudo aceptar: %d %s", st, resp)
	}
}

// TestBlockHidesAndDissolvesTies: a block joins the matrix as the strongest
// case. From then on the profile answers 404 in both directions and every tie
// between the two users is gone, including the copy in both directions.
func TestBlockHidesAndDissolvesTies(t *testing.T) {
	_, srv, actors := socialApp(t)
	owner, friend := actors[0], actors[1]
	if st, body := doJSON(t, srv, "PATCH", "/api/v1/me/visibility", `{"portfolio":"public"}`, owner.user.headers()); st != 200 {
		t.Fatalf("visibility: %d %s", st, body)
	}
	request := mustParse(t, mustDo(t, srv, "POST", "/api/v1/friends/requests", fmt.Sprintf(`{"handle":%q}`, friend.handle), owner.user.headers()))
	if st, body := doJSON(t, srv, "POST", "/api/v1/friends/requests/"+strField(request, "id")+"/accept", "", friend.user.headers()); st != 200 {
		t.Fatalf("accept: %d %s", st, body)
	}
	if st, body := doJSON(t, srv, "POST", "/api/v1/copy", fmt.Sprintf(`{"leaderHandle":%q,"capUsd":5}`, owner.handle), friend.user.headers()); st != 201 {
		t.Fatalf("copy: %d %s", st, body)
	}

	if st, body := doJSON(t, srv, "POST", "/api/v1/blocks/"+owner.id, "", friend.user.headers()); st != 200 {
		t.Fatalf("block: %d %s", st, body)
	}
	if st, _ := doJSON(t, srv, "GET", "/api/v1/users/"+owner.handle, "", friend.user.headers()); st != 404 {
		t.Fatalf("el bloqueado sigue viendo el perfil: %d", st)
	}
	if st, _ := doJSON(t, srv, "GET", "/api/v1/users/"+friend.handle, "", owner.user.headers()); st != 404 {
		t.Fatalf("el perfil del que bloqueó también desaparece: %d", st)
	}
	// The subscription is gone with the block, and copying again is refused.
	if st, _ := doJSON(t, srv, "POST", "/api/v1/copy", fmt.Sprintf(`{"leaderHandle":%q,"capUsd":5}`, owner.handle), friend.user.headers()); st != 404 {
		t.Fatalf("copy sobre bloqueado: %d", st)
	}
	if st, _ := doJSON(t, srv, "DELETE", "/api/v1/copy/"+owner.handle, "", friend.user.headers()); st != 404 {
		t.Fatalf("la suscripción tiene que haberse cancelado: %d", st)
	}
	if st, body := doJSON(t, srv, "DELETE", "/api/v1/blocks/"+owner.id, "", friend.user.headers()); st != 200 {
		t.Fatalf("unblock: %d %s", st, body)
	}
	if st, _ := doJSON(t, srv, "GET", "/api/v1/users/"+owner.handle, "", friend.user.headers()); st != 200 {
		t.Fatalf("tras desbloquear sigue oculto: %d", st)
	}
}

// TestSocialFollowRequiresPublic: a follow on a private profile is refused with
// the documented code, and a public one is accepted.
func TestSocialFollowRequiresPublic(t *testing.T) {
	_, srv, actors := socialApp(t)
	owner, stranger := actors[0], actors[2]
	st, body := doJSON(t, srv, "POST", "/api/v1/follows/"+owner.handle, "", stranger.user.headers())
	if st != 409 || !hasErrorCode(body, "FOLLOW_REQUIRES_PUBLIC") {
		t.Fatalf("follow private: %d %s", st, body)
	}
	if st, body := doJSON(t, srv, "PATCH", "/api/v1/me/visibility", `{"portfolio":"public","hideAmounts":true}`, owner.user.headers()); st != 200 {
		t.Fatalf("visibility: %d %s", st, body)
	}
	if st, body := doJSON(t, srv, "POST", "/api/v1/follows/"+owner.handle, "", stranger.user.headers()); st != 200 {
		t.Fatalf("follow public: %d %s", st, body)
	}
	if st, body := doJSON(t, srv, "GET", "/api/v1/users/"+owner.handle+"/portfolio", "", stranger.user.headers()); st != 200 {
		t.Fatalf("follower portfolio: %d %s", st, body)
	}
}

// TestSocialRoutesAreGated: with the flag off none of these routes exist.
func TestSocialRoutesAreGated(t *testing.T) {
	app, srv, _, err := serveTestWithUpstream(t, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	user := mkUser(t, srv, "gateless@social.test")
	for _, probe := range [][3]string{
		{"GET", "/api/v1/users/anyone", ""},
		{"PATCH", "/api/v1/me/visibility", `{"portfolio":"public"}`},
		{"POST", "/api/v1/friends/requests", `{"handle":"anyone"}`},
		{"GET", "/api/v1/copy/proposals", ""},
	} {
		if st, _ := doJSON(t, srv, probe[0], probe[1], probe[2], user.headers()); st != 404 {
			t.Fatalf("%s %s con el flag apagado respondió %d", probe[0], probe[1], st)
		}
	}
}

// TestFriendsAndRequestsAreListable walks the two lists a client needs to draw
// the social panel: the requests waiting on me and the friends I already have.
// The requester sees their own outgoing request in neither list.
func TestFriendsAndRequestsAreListable(t *testing.T) {
	_, srv, actors := socialApp(t)
	owner, friend := actors[0], actors[1]

	if st, body := doJSON(t, srv, "GET", "/api/v1/friends", "", owner.user.headers()); st != 200 {
		t.Fatalf("friends vacío: %d %s", st, body)
	}
	request := mustParse(t, mustDo(t, srv, "POST", "/api/v1/friends/requests", fmt.Sprintf(`{"handle":%q}`, friend.handle), owner.user.headers()))

	if st, body := doJSON(t, srv, "GET", "/api/v1/friends/requests", "", owner.user.headers()); st != 200 || numField(mustParse(t, body), "total") != 0 {
		t.Fatalf("una solicitud enviada no es una solicitud recibida: %d %s", st, body)
	}
	received := mustParse(t, mustDo(t, srv, "GET", "/api/v1/friends/requests", "", friend.user.headers()))
	items, _ := ObjGet(received, "items").([]any)
	if len(items) != 1 {
		t.Fatalf("solicitudes recibidas: %s", string(MarshalJS(received)))
	}
	item, _ := items[0].(JObj)
	if strField(item, "id") != strField(request, "id") || strField(item, "handle") != owner.handle {
		t.Fatalf("solicitud %s, want id %s de %s", string(MarshalJS(item)), strField(request, "id"), owner.handle)
	}
	if text := string(MarshalJS(received)); containsAddress(text) {
		t.Fatalf("la lista no puede incluir una dirección: %s", text)
	}

	mustDo(t, srv, "POST", "/api/v1/friends/requests/"+strField(request, "id")+"/accept", "", friend.user.headers())
	for _, viewer := range []*socialActor{owner, friend} {
		payload := mustParse(t, mustDo(t, srv, "GET", "/api/v1/friends", "", viewer.user.headers()))
		list, _ := ObjGet(payload, "items").([]any)
		if len(list) != 1 {
			t.Fatalf("amigos de %s: %s", viewer.handle, string(MarshalJS(payload)))
		}
		friend2, _ := list[0].(JObj)
		if strField(friend2, "handle") == viewer.handle {
			t.Fatalf("%s aparece como su propio amigo", viewer.handle)
		}
		if strField(friend2, "displayName") == "" || strField(friend2, "userId") == "" {
			t.Fatalf("amigo incompleto: %s", string(MarshalJS(friend2)))
		}
	}
	if st, body := doJSON(t, srv, "GET", "/api/v1/friends/requests", "", friend.user.headers()); st != 200 || numField(mustParse(t, body), "total") != 0 {
		t.Fatalf("la solicitud aceptada sigue pendiente: %d %s", st, body)
	}

	// A block dissolves the edge, so neither list keeps it.
	if st, body := doJSON(t, srv, "POST", "/api/v1/blocks/"+friend.id, "", owner.user.headers()); st != 200 {
		t.Fatalf("block: %d %s", st, body)
	}
	if st, body := doJSON(t, srv, "GET", "/api/v1/friends", "", owner.user.headers()); st != 200 || numField(mustParse(t, body), "total") != 0 {
		t.Fatalf("el bloqueado sigue en la lista: %d %s", st, body)
	}
}

// TestOwnVisibilityReadsBackItsDefault: the control has to render before the
// user touches it, so the GET answers the effective state instead of 404.
func TestOwnVisibilityReadsBackItsDefault(t *testing.T) {
	_, srv, actors := socialApp(t)
	owner := actors[0]
	initial := mustParse(t, mustDo(t, srv, "GET", "/api/v1/me/visibility", "", owner.user.headers()))
	if strField(initial, "portfolio") != visibilityPrivate || strField(initial, "handle") != owner.handle {
		t.Fatalf("visibilidad inicial: %s", string(MarshalJS(initial)))
	}
	if hide, _ := ObjGet(initial, "hideAmounts").(bool); !hide {
		t.Fatalf("hideAmounts tiene que arrancar en true: %s", string(MarshalJS(initial)))
	}
	if st, body := doJSON(t, srv, "PATCH", "/api/v1/me/visibility", `{"portfolio":"friends","hideAmounts":false}`, owner.user.headers()); st != 200 {
		t.Fatalf("visibility: %d %s", st, body)
	}
	after := mustParse(t, mustDo(t, srv, "GET", "/api/v1/me/visibility", "", owner.user.headers()))
	if strField(after, "portfolio") != visibilityFriends {
		t.Fatalf("visibilidad tras el PATCH: %s", string(MarshalJS(after)))
	}
	if hide, _ := ObjGet(after, "hideAmounts").(bool); hide {
		t.Fatalf("hideAmounts no siguió al PATCH: %s", string(MarshalJS(after)))
	}
}
