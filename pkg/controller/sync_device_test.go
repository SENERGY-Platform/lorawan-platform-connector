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
	"log/slog"
	"testing"

	"github.com/SENERGY-Platform/lorawan-platform-connector/pkg/log"
	"github.com/SENERGY-Platform/models/go/models"
	"github.com/chirpstack/chirpstack/api/go/v4/api"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestIsDevEui(t *testing.T) {
	for id, want := range map[string]bool{
		"0123456789abcdef":          true,
		"0123456789ABCDEF":          true,
		"0123456789abcde":           false,
		"0123456789abcdef0":         false,
		"zigbee:0x00178801087139d7": false,
		"0123456789abcdeg":          false,
		"0123456789abcdef\n":        false,
		"":                          false,
	} {
		if got := isDevEui(id); got != want {
			t.Errorf("isDevEui(%q) = %v, want %v", id, got, want)
		}
	}
}

// fakeDeviceService records the DevEUIs it is asked for and knows no device.
type fakeDeviceService struct {
	api.DeviceServiceClient
	gets *[]string
}

func (f fakeDeviceService) Get(_ context.Context, in *api.GetDeviceRequest, _ ...grpc.CallOption) (*api.GetDeviceResponse, error) {
	*f.gets = append(*f.gets, in.DevEui)
	return nil, status.Error(codes.NotFound, "not found")
}

func TestDeleteChirpDevice(t *testing.T) {
	if log.Logger == nil {
		log.Logger = slog.New(slog.DiscardHandler)
	}
	for localId, wantGets := range map[string][]string{
		"2CF7F1C0723000D2":          {"2cf7f1c0723000d2"},
		"2cf7f1c0723000d2":          {"2cf7f1c0723000d2"},
		"zigbee:0x00178801087139d7": nil,
	} {
		gets := []string{}
		c := &Controller{chirpDevice: fakeDeviceService{gets: &gets}}
		if err := c.deleteChirpDevice(context.Background(), models.Device{Id: "d", LocalId: localId}); err != nil {
			t.Errorf("%q: %v", localId, err)
		}
		if len(gets) != len(wantGets) || (len(gets) == 1 && gets[0] != wantGets[0]) {
			t.Errorf("%q: chirpstack asked for %v, want %v", localId, gets, wantGets)
		}
	}
}
