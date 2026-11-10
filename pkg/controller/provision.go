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
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Nerzal/gocloak/v13"
	"github.com/SENERGY-Platform/lorawan-platform-connector/pkg/log"
	"github.com/SENERGY-Platform/lorawan-platform-connector/pkg/model"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/chirpstack/chirpstack/api/go/v4/api"
)

const appName = "platform-integration"
const encoding = api.Encoding_PROTOBUF

// ProvisionUser creates a tenant and integration for the given user. chirpUserId is the id of the user in chirpstack. If the user does not exist (empty chirpUserId), it will be created.
func (c *Controller) ProvisionUser(ctx context.Context, chirpUserId string, userInfo *model.UserInfo) (err error) {
	// input validation
	if userInfo == nil {
		return errors.Join(model.ErrBadRequest, fmt.Errorf("userInfo is nil"))
	}
	if userInfo.PreferredUsername == nil {
		return errors.Join(model.ErrBadRequest, fmt.Errorf("userInfo has no preferred_username set"))
	}
	if userInfo.Email == nil {
		return errors.Join(model.ErrBadRequest, fmt.Errorf("userInfo has no email set"))
	}
	if userInfo.Sub == nil {
		return errors.Join(model.ErrBadRequest, fmt.Errorf("userInfo has no sub set"))
	}

	// get chirpstack user id
	if chirpUserId == "" {
		chirpUserId, err = c.getOrCreateChirpstackUserId(ctx, *userInfo.Email)
		if err != nil {
			return err
		}
	}

	// get tenant id
	tenantId, err := c.getOrCreateChirpstackTenantId(ctx, *userInfo.Email, *userInfo.Sub)
	if err != nil {
		return err
	}

	// add user to tenant if needed
	_, err = c.chirpTenant.GetUser(ctx, &api.GetTenantUserRequest{
		TenantId: tenantId,
		UserId:   chirpUserId,
	})
	if err != nil {
		if status.Code(err) == codes.NotFound {
			_, err = c.chirpTenant.AddUser(ctx, &api.AddTenantUserRequest{TenantUser: &api.TenantUser{
				TenantId:       tenantId,
				UserId:         chirpUserId,
				Email:          *userInfo.Email,
				IsGatewayAdmin: false,
				IsAdmin:        false,
				IsDeviceAdmin:  false,
			}})
			if err != nil {
				return err
			}
		} else {
			return err
		}
	}

	// get app id
	appId, err := c.getOrCreateChirpstackAppId(ctx, tenantId)
	if err != nil {
		return err
	}

	// update or create integration
	endpoint := fmt.Sprintf("%s:%s%s", c.config.Host, strconv.FormatUint(uint64(c.config.ServerPort), 10), model.EventPath)
	integration, err := c.chirpApp.GetHttpIntegration(ctx, &api.GetHttpIntegrationRequest{
		ApplicationId: appId,
	})
	if err == nil {
		if integration.Integration.EventEndpointUrl != endpoint || integration.Integration.Encoding != encoding {
			_, err = c.chirpApp.DeleteHttpIntegration(ctx, &api.DeleteHttpIntegrationRequest{
				ApplicationId: appId,
			})
			if err != nil {
				return err
			}
			err = c.createIntegration(ctx, appId, *userInfo.Sub, endpoint)
		}
	} else if status.Code(err) == codes.NotFound {
		err = c.createIntegration(ctx, appId, *userInfo.Sub, endpoint)
	} else {
		return err
	}
	if err != nil {
		return err
	}

	return nil
}

func (c *Controller) ProvisionAllUsers() (err error) {
	getUsersCtx, getUsersCf := context.WithTimeout(context.Background(), 10*time.Second)
	defer getUsersCf()
	kcUsers, err := c.keycloakUsers(getUsersCtx)
	mux := sync.Mutex{}
	if err != nil {
		return err
	}
	wg := sync.WaitGroup{}
	for _, kcUser := range kcUsers {
		wg.Go(func() {
			provisionCtx, provisionCf := context.WithTimeout(context.Background(), 10*time.Second)
			err2 := c.ProvisionUser(provisionCtx, "", model.UserInfoFromUser(kcUser))
			if err2 != nil {
				mux.Lock()
				err = errors.Join(err, fmt.Errorf("unable to provision user %s", *kcUser.Username), err2)
				mux.Unlock()
			}
			provisionCf()
		})
	}
	wg.Wait()
	return err
}

func (c *Controller) DeleteUser(ctx context.Context, email string) error {
	// get ids
	userId, err := c.getOrCreateChirpstackUserId(ctx, email)
	if err != nil {
		return err
	}
	tenantId, err := c.getOrCreateChirpstackTenantId(ctx, email, "") // will be deleted anyway
	if err != nil {
		return err
	}

	// delete
	_, err = c.chirpUserClient.Delete(ctx, &api.DeleteUserRequest{Id: userId})
	if err != nil {
		return err
	}
	_, err = c.chirpTenant.Delete(ctx, &api.DeleteTenantRequest{Id: tenantId})
	if err != nil {
		return err
	}
	return nil
}

func (c *Controller) DeleteOutdatedUsers() error {
	ctx, cf := context.WithTimeout(context.Background(), 10*time.Second)
	kcUsers, err := c.keycloakUsers(ctx)
	cf()
	if err != nil {
		return err
	}

	var limit uint32 = 1000
	var offset uint32 = 0
	chirpUsers := []*api.UserListItem{}
	cont := true
	for cont {
		ctx, cf = context.WithTimeout(context.Background(), 10*time.Second)
		users, err := c.chirpUserClient.List(ctx, &api.ListUsersRequest{Limit: limit, Offset: offset})
		cf()
		if err != nil {
			return err
		}
		chirpUsers = append(chirpUsers, users.GetResult()...)
		cont = len(users.GetResult()) == int(limit)
		offset += limit
	}
	wg := sync.WaitGroup{}
	mux := sync.Mutex{}

	for _, chirpUser := range chirpUsers {
		if slices.Contains(c.config.ChirpstackProtectedUsers, chirpUser.Email) {
			continue
		}
		wg.Go(func() {
			// search matching keycloak user
			match := false
			for _, kcUser := range kcUsers {
				if kcUser == nil || kcUser.Email == nil {
					continue
				}
				if chirpUser.Email == *kcUser.Email {
					match = true
					break
				}
			}
			if match {
				return
			}
			// no matching keycloak user in the list; confirm before deleting
			ctx, cf := context.WithTimeout(context.Background(), 10*time.Second)
			defer cf()
			exists, err2 := c.keycloakUserExists(ctx, chirpUser.Email)
			if err2 == nil && !exists {
				err2 = c.DeleteUser(ctx, chirpUser.Email)
			}
			if err2 != nil {
				mux.Lock()
				err = errors.Join(err, fmt.Errorf("unable to delete chirpstack user %s", chirpUser.Email), err2)
				mux.Unlock()
				return
			}
		})
	}
	wg.Wait()
	return err
}

func prepareTenant(email string, userid string) *api.Tenant {
	return &api.Tenant{
		Name:                email,
		PrivateGatewaysUp:   true,
		PrivateGatewaysDown: true,
		CanHaveGateways:     true,
		Tags: map[string]string{
			"Managed-By":         "lorawan-platform-connector",
			model.ChirpTagUserId: userid,
		},
	}
}

func (c *Controller) createTenant(ctx context.Context, email string, userid string) (tenant *api.CreateTenantResponse, err error) {
	return c.chirpTenant.Create(ctx, &api.CreateTenantRequest{
		Tenant: prepareTenant(email, userid),
	})
}

func (c *Controller) createApp(ctx context.Context, tenantId string) (app *api.CreateApplicationResponse, err error) {
	return c.chirpApp.Create(ctx, &api.CreateApplicationRequest{
		Application: &api.Application{
			Name:        appName,
			Description: "automatic intgegration managed by lorawan-platform-connector",
			TenantId:    tenantId,
		},
	})
}

func (c *Controller) createIntegration(ctx context.Context, appId string, platformUserId string, endpoint string) (err error) {
	_, err = c.chirpApp.CreateHttpIntegration(ctx, &api.CreateHttpIntegrationRequest{
		Integration: &api.HttpIntegration{
			ApplicationId: appId,
			Headers: map[string]string{
				"X-UserID": platformUserId,
			},
			Encoding:         encoding,
			EventEndpointUrl: endpoint,
		},
	})
	return err
}

func (c *Controller) getOrCreateChirpstackUserId(ctx context.Context, email string) (string, error) {
	var limit uint32 = 1000
	var offset uint32 = 0
	cont := true
	for cont {
		users, err := c.chirpUserClient.List(ctx, &api.ListUsersRequest{Limit: limit, Offset: offset})
		if err != nil {
			return "", err
		}
		for _, user := range users.GetResult() {
			if user.Email == email {
				return user.Id, nil
			}
		}
		cont = len(users.GetResult()) == int(limit)
		offset += limit
	}
	// not found, creating
	userCreateResp, err := c.chirpUserClient.Create(ctx, &api.CreateUserRequest{
		User: &api.User{
			Email:    email,
			IsActive: true,
			IsAdmin:  false,
			Note:     "Created by lorawan-platform-connector",
		},
		// ChirpStack rejects a password shorter than 8 characters, an empty one
		// included. Users log in through keycloak, so the password is random and
		// discarded: nobody can use it to log in.
		Password: rand.Text(),
	})
	if err != nil {
		return "", err
	}
	return userCreateResp.GetId(), err
}

// getOrCreateChirpstackTenantId returns the id of the tenant named email and
// creates it if there is none. Calls for the same email run one at a time: two
// concurrent calls both found no tenant and both created one, and from then on
// every lookup failed with "found multiple tenants". The lock only holds within
// this process, which is enough for the single replica the connector runs as.
func (c *Controller) getOrCreateChirpstackTenantId(ctx context.Context, email string, userid string) (string, error) {
	lock, _ := c.tenantLocks.LoadOrStore(strings.ToLower(email), &sync.Mutex{})
	lock.(*sync.Mutex).Lock()
	defer lock.(*sync.Mutex).Unlock()

	tenants, err := c.chirpstackTenantsNamed(ctx, email)
	if err != nil {
		return "", err
	}
	if len(tenants) == 0 {
		tenant, err := c.createTenant(ctx, email, userid)
		if err != nil {
			return "", err
		}
		return tenant.Id, nil
	} else if len(tenants) > 1 {
		ids := []string{}
		for _, tenant := range tenants {
			ids = append(ids, tenant.Id)
		}
		log.Logger.Error("found multiple tenants", "email", email, "tenant_ids", ids)
		return "", fmt.Errorf("found multiple tenants")
	} else if c.config.UpdateTenants {
		t := prepareTenant(email, userid)
		t.Id = tenants[0].Id
		_, err = c.chirpTenant.Update(ctx, &api.UpdateTenantRequest{Tenant: t})
		if err != nil {
			return "", err
		}
		return tenants[0].Id, nil
	}
	return tenants[0].Id, nil

}

// chirpstackTenantsNamed returns the tenants named email, ignoring case. The
// search of ChirpStack matches substrings (name ILIKE '%search%'), so it also
// returns the tenant of everyone whose email contains this one; DeleteUser would
// have deleted that tenant when the user's own was missing.
func (c *Controller) chirpstackTenantsNamed(ctx context.Context, email string) (result []*api.TenantListItem, err error) {
	const limit = 100
	for offset := uint32(0); ; offset += limit {
		resp, err := c.chirpTenant.List(ctx, &api.ListTenantsRequest{Search: email, Limit: limit, Offset: offset})
		if err != nil {
			return nil, err
		}
		for _, tenant := range resp.GetResult() {
			if strings.EqualFold(tenant.Name, email) {
				result = append(result, tenant)
			}
		}
		if len(resp.GetResult()) < limit {
			return result, nil
		}
	}
}

func (c *Controller) getOrCreateChirpstackAppId(ctx context.Context, tenantId string) (string, error) {
	appList, err := c.chirpApp.List(ctx, &api.ListApplicationsRequest{TenantId: tenantId, Search: appName, Limit: 2})
	if err != nil {
		return "", err
	}

	if len(appList.Result) == 0 {
		app, err := c.createApp(ctx, tenantId)
		if err != nil {
			return "", err
		}
		return app.Id, nil
	} else if len(appList.Result) > 1 {
		log.Logger.Error("found multiple apps", "tenant_id", tenantId)
		return "", fmt.Errorf("found multiple apps")
	} else {
		return appList.Result[0].Id, nil
	}
}

// keycloakUsers reads every user of the master realm. Without first and max,
// keycloak answers with its first 100 users only, and the callers treat the
// result as complete: DeleteOutdatedUsers deletes the ChirpStack user and its
// tenant for everyone missing from it.
func (c *Controller) keycloakUsers(ctx context.Context) (result []*gocloak.User, err error) {
	const pageSize = 100
	for first := 0; ; first += pageSize {
		page, err := c.gocloakClient.GetUsers(ctx, c.accessToken(), "master", gocloak.GetUsersParams{
			First: gocloak.IntP(first),
			Max:   gocloak.IntP(pageSize),
		})
		if err != nil {
			return nil, err
		}
		result = append(result, page...)
		if len(page) < pageSize {
			return result, nil
		}
	}
}

// keycloakUserExists looks the email up directly, so that a deletion does not
// rest on the list alone: a user removed from keycloak while keycloakUsers pages
// through the realm shifts the later pages and leaves someone else out.
func (c *Controller) keycloakUserExists(ctx context.Context, email string) (bool, error) {
	users, err := c.gocloakClient.GetUsers(ctx, c.accessToken(), "master", gocloak.GetUsersParams{
		Email: gocloak.StringP(email),
		Exact: gocloak.BoolP(true),
	})
	if err != nil {
		return false, err
	}
	//compared here as well, in case exact is ignored and the search matches substrings
	return slices.ContainsFunc(users, func(user *gocloak.User) bool {
		return user != nil && user.Email != nil && strings.EqualFold(*user.Email, email)
	}), nil
}
