// Copyright 2026 The frp Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package validation

import (
	"testing"

	"github.com/stretchr/testify/require"

	v1 "github.com/fatedier/frp/pkg/config/v1"
)

func TestValidateUpstreamProxy(t *testing.T) {
	for addr, valid := range map[string]bool{
		"": true, "proxy.example.com:3128": true, "10.0.0.1:3128": true, "[::1]:3128": true,
		":3128":             true, // to Go this is the local machine
		"proxy.example.com": false, "proxy.example.com:": false, "proxy.example.com:http": false, "proxy.example.com:65536": false,
		"http://proxy.example.com:3128": false, "http://user:secret@proxy.example.com:3128": false,
	} {
		err := ValidateClientPluginOptions(&v1.HTTPProxyPluginOptions{UpstreamProxy: addr})
		if valid {
			require.NoError(t, err, addr)
			continue
		}
		require.ErrorContains(t, err, "upstreamProxy", addr)
		require.NotContains(t, err.Error(), "secret")
	}
}

func TestValidateAllowedHostsWithLocalAddr(t *testing.T) {
	const localAddr = "127.0.0.1:443"
	require.NoError(t, ValidateClientPluginOptions(&v1.HTTP2HTTPSPluginOptions{LocalAddr: localAddr}))
	for _, hosts := range [][]string{{}, {"git.example.com"}} {
		require.NoError(t, ValidateClientPluginOptions(&v1.HTTP2HTTPSPluginOptions{AllowedHosts: hosts}))
		err := ValidateClientPluginOptions(&v1.HTTP2HTTPSPluginOptions{LocalAddr: localAddr, AllowedHosts: hosts})
		require.ErrorContains(t, err, "localAddr")
	}
}
