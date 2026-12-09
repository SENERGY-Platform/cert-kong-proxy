/*
 * Copyright 2025 InfAI (CC SES)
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

package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	log_ "log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/SENERGY-Platform/cert-kong-proxy/pkg/log"
	envldr "github.com/SENERGY-Platform/go-env-loader"

	"github.com/SENERGY-Platform/cert-certificate-authority/pkg/client"
	"github.com/SENERGY-Platform/cert-kong-proxy/pkg/api"
	"github.com/SENERGY-Platform/cert-kong-proxy/pkg/config"
	cacheLib "github.com/SENERGY-Platform/service-commons/pkg/cache"
	"github.com/SENERGY-Platform/service-commons/pkg/jwt"
)

func main() {
	// default configVal
	configVal := config.Config{
		CaUrl:           "http://localhost:8080",
		UpstreamUrl:     "https://api.senergy.infai.org",
		KeycloakUrl:     "https://auth.senergy.infai.org",
		LogHandler:      "text",
		LogLevel:        "debug",
		ServerPort:      8080,
		ServerPortHTTPS: 0,
		CertFile:        "local/ca.crt",
		KeyFile:         "local/ca.key",
	}

	// load config from environment
	if err := envldr.LoadEnv(&configVal); err != nil {
		log_.Fatal(err.Error())
		return
	}

	log.Init(configVal)

	caClient := client.NewClient(configVal.CaUrl)

	cache, err := cacheLib.New(cacheLib.Config{})
	if err != nil {
		log.Logger.Error(fmt.Sprintf("Unable to initialize cache: %v", err))
		return
	}
	upstreamUrl, err := url.Parse(configVal.UpstreamUrl)
	if err != nil {
		log.Logger.Error(fmt.Sprintf("Unable to parse upstream URL: %v", err))
		return
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(upstreamUrl)
			r.SetXForwarded()
			// extract token from context and set as Authroization header
			token, ok := r.In.Context().Value(config.TokenContextKey).(string)
			if !ok {
				log.Logger.Error(fmt.Sprintf("Unable to extract token from context: %#v", r.In.Context().Value(config.TokenContextKey)))
			}
			r.Out.Header.Set("Authorization", token)
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	wg := &sync.WaitGroup{}

	// without KEYCLOAK_ASSERTION_KEYS the token source uses the legacy token exchange
	assertionKeys := jwt.AssertionKeys{}
	if configVal.KeycloakAssertionKeys != "" {
		assertionKeys, err = jwt.LoadAssertionKeys(configVal.KeycloakAssertionKeys)
		if err != nil {
			log.Logger.Error(fmt.Sprintf("Unable to load KEYCLOAK_ASSERTION_KEYS: %v", err))
			return
		}
	}
	tokens := jwt.NewJWTGrantTokenSource(configVal.KeycloakUrl, configVal.KeycloakClientId, configVal.KeycloakClientSecret, assertionKeys)

	validator := api.NewValidator(caClient, configVal, cache, tokens)

	if configVal.ServerPortHTTPS != 0 {
		httpshandler := api.NewHttpsHandler(proxy, validator)

		caCertPool := x509.NewCertPool()
		caCert, code, err := caClient.GetCA(nil)
		if err != nil {
			log.Logger.Error(fmt.Sprintf("Unable to get CA cert: %v (Code %d)", err, code))
			return
		}
		caCertPool.AddCert(caCert)

		tlsConfig := &tls.Config{
			ClientCAs:  caCertPool,
			ClientAuth: tls.RequireAndVerifyClientCert,
			MinVersion: tls.VersionTLS12,
		}
		server := &http.Server{Addr: fmt.Sprintf(":%d", configVal.ServerPortHTTPS),
			Handler:   httpshandler,
			TLSConfig: tlsConfig}

		go func() {
			log.Logger.Info("Starting HTTPS server on port " + strconv.FormatUint(uint64(configVal.ServerPortHTTPS), 10))
			err = server.ListenAndServeTLS(configVal.CertFile, configVal.KeyFile)
			if err != nil {
				log.Logger.Error(err.Error())
				cancel()
			}
		}()

		wg.Add(1)
		go func() {
			<-ctx.Done()
			shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer shutdownCancel()
			err = server.Shutdown(shutdownCtx)
			if err != nil {
				log.Logger.Error(err.Error())
			}
			wg.Done()
		}()
	}
	if configVal.ServerPort != 0 {
		httphandler := api.NewHttpHandler(proxy, validator)

		caCertPool := x509.NewCertPool()
		caCert, code, err := caClient.GetCA(nil)
		if err != nil {
			log.Logger.Error(fmt.Sprintf("Unable to get CA cert: %v (Code %d)", err, code))
			return
		}
		caCertPool.AddCert(caCert)
		server := &http.Server{Addr: fmt.Sprintf(":%d", configVal.ServerPort),
			Handler: httphandler,
		}

		go func() {
			log.Logger.Info("Starting HTTP server on port " + strconv.FormatUint(uint64(configVal.ServerPort), 10))
			err = server.ListenAndServe()
			if err != nil {
				log.Logger.Error(err.Error())
				cancel()
			}
		}()

		wg.Add(1)
		go func() {
			<-ctx.Done()
			shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer shutdownCancel()
			err = server.Shutdown(shutdownCtx)
			if err != nil {
				log.Logger.Error(err.Error())
			}
			wg.Done()
		}()
	}
	go func() {
		shutdown := make(chan os.Signal, 1)
		signal.Notify(shutdown, syscall.SIGINT, syscall.SIGTERM, syscall.SIGKILL)
		sig := <-shutdown
		log.Logger.Info("received shutdown signal", "signal", sig)
		cancel()
	}()

	wg.Wait()
}
