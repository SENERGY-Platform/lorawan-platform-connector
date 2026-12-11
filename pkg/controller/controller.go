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
	"crypto/tls"
	"sync"
	"time"

	"github.com/Nerzal/gocloak/v13"
	device_repo "github.com/SENERGY-Platform/device-repository/lib/client"
	"github.com/SENERGY-Platform/go-service-base/struct-logger/attributes"
	"github.com/SENERGY-Platform/lorawan-platform-connector/pkg/configuration"
	"github.com/SENERGY-Platform/lorawan-platform-connector/pkg/log"
	platform_connector_lib "github.com/SENERGY-Platform/platform-connector-lib"
	"github.com/chirpstack/chirpstack/api/go/v4/api"
	"github.com/go-redis/redis/v8"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

type Controller struct {
	config             configuration.Config
	chirpUserClient    api.UserServiceClient
	chirpTenant        api.TenantServiceClient
	chirpApp           api.ApplicationServiceClient
	chirpDevice        api.DeviceServiceClient
	chirpDeviceProfile api.DeviceProfileServiceClient
	chirpGateway       api.GatewayServiceClient
	gocloakClient      *gocloak.GoCloak
	jwt                *gocloak.JWT
	jwtMux             sync.RWMutex
	connector          *platform_connector_lib.Connector
	deviceRepo         device_repo.Interface
	rdb                *redis.Client
	tenantLocks        sync.Map // lowercase email -> *sync.Mutex, see getOrCreateChirpstackTenantId
}

func New(config configuration.Config, ctx context.Context) (*Controller, error) {
	// create chirpstack client
	conn, err := grpc.NewClient(config.ChirpstackUrl, grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{})), grpc.WithPerRPCCredentials(config.ChirpstackApiToken))
	if err != nil {
		return nil, err
	}

	chirpUserClient := api.NewUserServiceClient(conn)
	chirpTenant := api.NewTenantServiceClient(conn)
	chirpApp := api.NewApplicationServiceClient(conn)
	chirpDevice := api.NewDeviceServiceClient(conn)
	chirpDeviceProfile := api.NewDeviceProfileServiceClient(conn)
	chirpGateway := api.NewGatewayServiceClient(conn)

	// test connection
	gocloakCtx, chirpCf := context.WithTimeout(ctx, 10*time.Second)
	defer chirpCf()
	_, err = chirpTenant.List(gocloakCtx, nil)
	if err != nil {
		return nil, err
	}

	// create gocloak client
	gocloakClient := gocloak.NewClient(config.KeycloakUrl)
	gocloakCtx, gocloakCf := context.WithTimeout(ctx, 10*time.Second)
	defer gocloakCf()
	jwt, err := gocloakClient.LoginClient(gocloakCtx, config.KeycloakClientId, config.KeycloakClientSecret, "master")
	if err != nil {
		return nil, err
	}

	// create redis client
	rdb := newRedisClient(config)

	// create controller
	controller := &Controller{
		config:             config,
		chirpUserClient:    chirpUserClient,
		chirpTenant:        chirpTenant,
		chirpApp:           chirpApp,
		chirpDevice:        chirpDevice,
		chirpDeviceProfile: chirpDeviceProfile,
		chirpGateway:       chirpGateway,
		jwt:                jwt,
		gocloakClient:      gocloakClient,
		jwtMux:             sync.RWMutex{},
		rdb:                rdb,
	}
	controller.deviceRepo = device_repo.NewClient(config.DeviceRepoUrl, func() (token string, err error) {
		return controller.accessToken(), nil
	})

	// setup token refresh
	go func() {
		timer := time.NewTimer(time.Duration(jwt.ExpiresIn-60) * time.Second)
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				// logged in without the lock and with a timeout: a keycloak that does
				// not answer delays the new token, but blocks no reader of the old one
				loginCtx, loginCf := context.WithTimeout(ctx, 30*time.Second)
				jwt, err := gocloakClient.LoginClient(loginCtx, config.KeycloakClientId, config.KeycloakClientSecret, "master")
				loginCf()
				if err != nil {
					log.Logger.Error("failed to refresh token", attributes.ErrorKey, err)
					timer.Reset(5 * time.Second)
					continue
				}
				controller.jwtMux.Lock()
				controller.jwt = jwt
				controller.jwtMux.Unlock()
				timer.Reset(time.Duration(jwt.ExpiresIn-60) * time.Second)
			}
		}
	}()

	// create connector
	if config.KafkaBootstrap != "" {
		err = controller.initConnector(ctx, config)
		if err != nil {
			return nil, err
		}
	}

	if !config.DisableSync {
		err = controller.setupSync(ctx)
		if err != nil {
			return nil, err
		}
		err = controller.Sync()
		if err != nil {
			log.Logger.Warn("unable to sync", attributes.ErrorKey, err)
		}
	} else {
		log.Logger.Warn("sync is disabled")
	}

	return controller, nil
}

// accessToken returns the connector's current access token. The lock is held
// only while the token is copied: held across a request, a request that does
// not return keeps the token refresh waiting, and every later reader queues
// behind the refresh.
func (c *Controller) accessToken() string {
	c.jwtMux.RLock()
	defer c.jwtMux.RUnlock()
	return c.jwt.AccessToken
}

// newRedisClient connects to the Redis of ChirpStack, with a password if one is set.
func newRedisClient(config configuration.Config) *redis.Client {
	return redis.NewClient(&redis.Options{
		Addr:     config.RedisUrl,
		Password: config.RedisPassword,
	})
}
