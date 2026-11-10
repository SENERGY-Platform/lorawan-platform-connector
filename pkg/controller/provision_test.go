/*
 * Copyright 2026 InfAI (CC SES)
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Nerzal/gocloak/v13"
	"github.com/SENERGY-Platform/lorawan-platform-connector/pkg/log"
	"github.com/chirpstack/chirpstack/api/go/v4/api"
	"google.golang.org/grpc"
)

// fakeKeycloakUsers answers the users endpoint of the master realm like keycloak
// does without max: with the first 100 users only. The email filter is the
// loosest a keycloak version applies, a case-insensitive substring search that
// ignores exact.
func fakeKeycloakUsers(t *testing.T, emails []string) *Controller {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/admin/realms/master/users" {
			t.Error("unexpected path", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		query := r.URL.Query()
		selected := []string{}
		for _, email := range emails {
			if filter := query.Get("email"); filter != "" && !strings.Contains(strings.ToLower(email), strings.ToLower(filter)) {
				continue
			}
			selected = append(selected, email)
		}
		first, _ := strconv.Atoi(query.Get("first"))
		max := 100
		if query.Has("max") {
			max, _ = strconv.Atoi(query.Get("max"))
		}
		first = min(first, len(selected))
		users := []gocloak.User{}
		for _, email := range selected[first:min(first+max, len(selected))] {
			users = append(users, gocloak.User{Email: gocloak.StringP(email)})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(users)
	}))
	t.Cleanup(server.Close)
	return &Controller{
		gocloakClient: gocloak.NewClient(server.URL),
		jwt:           &gocloak.JWT{AccessToken: "token"},
	}
}

// DeleteOutdatedUsers deleted the ChirpStack user and tenant of everyone past
// the first 100 keycloak users, because the list was read without paging
func TestKeycloakUsersReadsEveryPage(t *testing.T) {
	emails := []string{}
	for i := range 250 {
		emails = append(emails, fmt.Sprintf("user%03d@example.com", i))
	}
	c := fakeKeycloakUsers(t, emails)
	users, err := c.keycloakUsers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(users) != len(emails) {
		t.Fatal(len(users))
	}
	for i, user := range users {
		if *user.Email != emails[i] {
			t.Fatal(i, *user.Email)
		}
	}
}

func TestKeycloakUsersExactPageSize(t *testing.T) {
	emails := []string{}
	for i := range 200 {
		emails = append(emails, fmt.Sprintf("user%03d@example.com", i))
	}
	users, err := fakeKeycloakUsers(t, emails).keycloakUsers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(users) != len(emails) {
		t.Fatal(len(users))
	}
}

func TestKeycloakUserExists(t *testing.T) {
	c := fakeKeycloakUsers(t, []string{"anna@example.com", "johanna@example.com"})
	for email, expected := range map[string]bool{
		"anna@example.com":    true,
		"ANNA@example.com":    true,
		"hanna@example.com":   false, //found by the substring search as johanna, which is someone else
		"johanna@example.com": true,
		"nobody@example.com":  false,
	} {
		exists, err := c.keycloakUserExists(context.Background(), email)
		if err != nil {
			t.Fatal(err)
		}
		if exists != expected {
			t.Error(email, exists)
		}
	}
}

// fakeChirpUsers holds no users and records the password of every user created,
// rejecting it the way ChirpStack does
type fakeChirpUsers struct {
	api.UserServiceClient
	passwords []string
}

func (f *fakeChirpUsers) List(context.Context, *api.ListUsersRequest, ...grpc.CallOption) (*api.ListUsersResponse, error) {
	return &api.ListUsersResponse{}, nil
}

func (f *fakeChirpUsers) Create(_ context.Context, in *api.CreateUserRequest, _ ...grpc.CallOption) (*api.CreateUserResponse, error) {
	if len(in.Password) < 8 || len(in.Password) > 128 {
		return nil, fmt.Errorf("Password must be at least 8 characters")
	}
	f.passwords = append(f.passwords, in.Password)
	return &api.CreateUserResponse{Id: strconv.Itoa(len(f.passwords))}, nil
}

// ChirpStack rejects a user created without a password, so every keycloak user
// that had never logged in to ChirpStack failed to provision
func TestCreateChirpstackUserSetsRandomPassword(t *testing.T) {
	users := &fakeChirpUsers{}
	c := &Controller{chirpUserClient: users}
	for _, email := range []string{"anna@example.com", "johanna@example.com"} {
		if _, err := c.getOrCreateChirpstackUserId(context.Background(), email); err != nil {
			t.Fatal(email, err)
		}
	}
	if len(users.passwords) != 2 || users.passwords[0] == users.passwords[1] {
		t.Fatal(users.passwords)
	}
}

// fakeChirpTenants searches tenant names the way ChirpStack does, as a
// case-insensitive substring, and answers after a delay, so that concurrent
// lookups overlap like requests over the network
type fakeChirpTenants struct {
	api.TenantServiceClient
	mux     sync.Mutex
	tenants []*api.TenantListItem
}

func (f *fakeChirpTenants) add(name string) string {
	f.mux.Lock()
	defer f.mux.Unlock()
	id := strconv.Itoa(len(f.tenants) + 1)
	f.tenants = append(f.tenants, &api.TenantListItem{Id: id, Name: name})
	return id
}

func (f *fakeChirpTenants) named(name string) (count int) {
	f.mux.Lock()
	defer f.mux.Unlock()
	for _, tenant := range f.tenants {
		if tenant.Name == name {
			count++
		}
	}
	return count
}

func (f *fakeChirpTenants) List(_ context.Context, in *api.ListTenantsRequest, _ ...grpc.CallOption) (*api.ListTenantsResponse, error) {
	f.mux.Lock()
	matches := []*api.TenantListItem{}
	for _, tenant := range f.tenants {
		if strings.Contains(strings.ToLower(tenant.Name), strings.ToLower(in.Search)) {
			matches = append(matches, tenant)
		}
	}
	f.mux.Unlock()
	time.Sleep(5 * time.Millisecond)
	first := min(int(in.Offset), len(matches))
	return &api.ListTenantsResponse{
		TotalCount: uint32(len(matches)),
		Result:     matches[first:min(first+int(in.Limit), len(matches))],
	}, nil
}

func (f *fakeChirpTenants) Create(_ context.Context, in *api.CreateTenantRequest, _ ...grpc.CallOption) (*api.CreateTenantResponse, error) {
	return &api.CreateTenantResponse{Id: f.add(in.Tenant.Name)}, nil
}

// two concurrent lookups for the same email both found no tenant and both
// created one, and every later lookup failed with "found multiple tenants"
func TestGetOrCreateChirpstackTenantIdConcurrent(t *testing.T) {
	tenants := &fakeChirpTenants{}
	c := &Controller{chirpTenant: tenants}
	ids := make([]string, 20)
	wg := sync.WaitGroup{}
	for i := range ids {
		wg.Go(func() {
			id, err := c.getOrCreateChirpstackTenantId(context.Background(), "anna@example.com", "user-id")
			if err != nil {
				t.Error(err)
			}
			ids[i] = id
		})
	}
	wg.Wait()
	if count := tenants.named("anna@example.com"); count != 1 {
		t.Fatal("tenants created:", count)
	}
	for _, id := range ids {
		if id != ids[0] {
			t.Fatal(ids)
		}
	}
}

// the search of ChirpStack matches substrings, so the tenant of
// a.zschoernig@infai.org counted as one of zschoernig@infai.org
func TestGetOrCreateChirpstackTenantIdIgnoresSubstringMatches(t *testing.T) {
	tenants := &fakeChirpTenants{}
	other := tenants.add("a.zschoernig@infai.org")
	c := &Controller{chirpTenant: tenants}
	own, err := c.getOrCreateChirpstackTenantId(context.Background(), "zschoernig@infai.org", "user-id")
	if err != nil {
		t.Fatal(err)
	}
	if own == other || tenants.named("zschoernig@infai.org") != 1 {
		t.Fatal(own, other)
	}
	for email, expected := range map[string]string{
		"zschoernig@infai.org":   own,
		"ZSCHOERNIG@infai.org":   own,
		"a.zschoernig@infai.org": other,
	} {
		id, err := c.getOrCreateChirpstackTenantId(context.Background(), email, "user-id")
		if err != nil {
			t.Fatal(email, err)
		}
		if id != expected {
			t.Error(email, id, expected)
		}
	}
}

// the own tenant can come after more substring matches than one page holds
func TestGetOrCreateChirpstackTenantIdReadsEveryPage(t *testing.T) {
	tenants := &fakeChirpTenants{}
	for i := range 250 {
		tenants.add(fmt.Sprintf("x%03d.anna@example.com", i))
	}
	own := tenants.add("anna@example.com")
	c := &Controller{chirpTenant: tenants}
	id, err := c.getOrCreateChirpstackTenantId(context.Background(), "anna@example.com", "user-id")
	if err != nil {
		t.Fatal(err)
	}
	if id != own || tenants.named("anna@example.com") != 1 {
		t.Fatal(id, own)
	}
}

func TestGetOrCreateChirpstackTenantIdMultiple(t *testing.T) {
	if log.Logger == nil {
		log.Logger = slog.New(slog.DiscardHandler)
	}
	tenants := &fakeChirpTenants{}
	tenants.add("anna@example.com")
	tenants.add("anna@example.com")
	c := &Controller{chirpTenant: tenants}
	if _, err := c.getOrCreateChirpstackTenantId(context.Background(), "anna@example.com", "user-id"); err == nil {
		t.Fatal("expected an error")
	}
}
