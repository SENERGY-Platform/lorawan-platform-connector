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
	"testing"

	envldr "github.com/SENERGY-Platform/go-env-loader"
	"github.com/SENERGY-Platform/lorawan-platform-connector/pkg/configuration"
)

func TestRedisClientTakesPasswordFromEnvironment(t *testing.T) {
	t.Setenv("REDIS_URL", "redis:6379")
	t.Setenv("REDIS_PASSWORD", "secret-from-env")
	var config configuration.Config
	if err := envldr.LoadEnvUserParser(&config, nil, configuration.GetTypeParser(), nil); err != nil {
		t.Fatal(err)
	}
	options := newRedisClient(config).Options()
	if options.Addr != "redis:6379" || options.Password != "secret-from-env" {
		t.Fatalf("got addr %q and password %q", options.Addr, options.Password)
	}
}

func TestRedisClientWithoutPassword(t *testing.T) {
	options := newRedisClient(configuration.Config{RedisUrl: "redis:6379"}).Options()
	if options.Password != "" {
		t.Fatalf("got password %q, want none", options.Password)
	}
}
