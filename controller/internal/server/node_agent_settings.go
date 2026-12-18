// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"errors"

	"github.com/dsx-ai-factory/nvke/controller/api"
	"github.com/dsx-ai-factory/nvke/controller/internal/constants"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/keys"
)

var (
	ErrNodeAgentAuthenticationNotExclusive = errors.New("node-agent tlsJWT authentication takes at most one of tokenExchange or metadataService")
	ErrNodeAgentDialAddressNotExclusive    = errors.New("node-agent dialAddress takes at most one of machineAddress or machineAnnotation")
)

func defaultNodeAgentDialAddress(dialAddress *api.NodeAgentDialAddress) api.NodeAgentDialAddress {
	if dialAddress == nil || (dialAddress.MachineAddress == nil && dialAddress.MachineAnnotation == nil) {
		return api.NodeAgentDialAddress{MachineAddress: &api.NodeAgentMachineAddressDial{}}
	}
	out := api.NodeAgentDialAddress{MachineAddress: dialAddress.MachineAddress}
	if dialAddress.MachineAnnotation != nil {
		key := keys.MachineAgentDialAddress.String()
		if dialAddress.MachineAnnotation.Key != nil && *dialAddress.MachineAnnotation.Key != "" {
			key = *dialAddress.MachineAnnotation.Key
		}
		out.MachineAnnotation = &api.NodeAgentMachineAnnotationDial{Key: &key}
	}
	return out
}

func defaultNodeAgentAuthentication(authentication *api.NodeAgentAuthentication) *api.NodeAgentAuthentication {
	if authentication == nil || authentication.TLSJWT == nil {
		return nil
	}
	if authentication.TLSJWT.TokenExchange == nil && authentication.TLSJWT.MetadataService == nil {
		return nil
	}
	tlsJWT := &api.NodeAgentTLSJWTAuth{TokenExchange: authentication.TLSJWT.TokenExchange}
	if authentication.TLSJWT.MetadataService != nil {
		baseURL := constants.DSXMetadataServiceURL
		if authentication.TLSJWT.MetadataService.BaseURL != nil && *authentication.TLSJWT.MetadataService.BaseURL != "" {
			baseURL = *authentication.TLSJWT.MetadataService.BaseURL
		}
		tlsJWT.MetadataService = &api.NodeAgentMetadataServiceAuth{BaseURL: &baseURL}
	}
	return &api.NodeAgentAuthentication{TLSJWT: tlsJWT}
}

func defaultNodeAgentSettings(settings *api.NodeAgentSettings) api.NodeAgentSettings {
	var auth *api.NodeAgentAuthentication
	var dial *api.NodeAgentDialAddress
	if settings != nil {
		auth = settings.Authentication
		dial = settings.DialAddress
	}
	defaultedDial := defaultNodeAgentDialAddress(dial)
	return api.NodeAgentSettings{
		Authentication: defaultNodeAgentAuthentication(auth),
		DialAddress:    &defaultedDial,
	}
}

func validateNodeAgentSettings(settings api.NodeAgentSettings) error {
	if err := validateNodeAgentAuthentication(settings.Authentication); err != nil {
		return err
	}
	return validateNodeAgentDialAddress(*settings.DialAddress)
}

func validateNodeAgentDialAddress(dialAddress api.NodeAgentDialAddress) error {
	if dialAddress.MachineAddress != nil && dialAddress.MachineAnnotation != nil {
		return ErrNodeAgentDialAddressNotExclusive
	}
	return nil
}

func nodeAgentDialAddressEquivalent(a, b *db.NodeAgentDialAddress) bool {
	left, right := &db.NodeAgentSettings{DialAddress: a}, &db.NodeAgentSettings{DialAddress: b}
	return left.MachineAnnotationDialKey() == right.MachineAnnotationDialKey()
}

// validateNodeAgentAuthentication runs before conversion, so the converter
// can pick a source without validating.
func validateNodeAgentAuthentication(authentication *api.NodeAgentAuthentication) error {
	if authentication == nil {
		return nil
	}
	if authentication.TLSJWT.TokenExchange != nil && authentication.TLSJWT.MetadataService != nil {
		return ErrNodeAgentAuthenticationNotExclusive
	}
	return nil
}

// nodeAgentAuthenticationEquivalent compares blocks by what they resolve to,
// so resending the default does not read as a change.
func nodeAgentAuthenticationEquivalent(a, b *db.NodeAgentAuthentication) bool {
	left, right := &db.NodeAgentSettings{Authentication: a}, &db.NodeAgentSettings{Authentication: b}
	return left.TokenSource().Effective() == right.TokenSource().Effective() &&
		left.MetadataServiceBaseURL() == right.MetadataServiceBaseURL()
}

func dbNodeAgentSettingsFromAPI(settings api.NodeAgentSettings) *db.NodeAgentSettings {
	return &db.NodeAgentSettings{
		Authentication: dbNodeAgentAuthenticationFromAPI(settings.Authentication),
		DialAddress:    dbNodeAgentDialAddressFromAPI(*settings.DialAddress),
	}
}

func dbNodeAgentDialAddressFromAPI(dialAddress api.NodeAgentDialAddress) *db.NodeAgentDialAddress {
	if dialAddress.MachineAnnotation != nil {
		return &db.NodeAgentDialAddress{MachineAnnotation: &db.NodeAgentMachineAnnotationDial{Key: *dialAddress.MachineAnnotation.Key}}
	}
	return &db.NodeAgentDialAddress{MachineAddress: &db.NodeAgentMachineAddressDial{}}
}

func apiNodeAgentDialAddressFromDB(dialAddress *db.NodeAgentDialAddress) *api.NodeAgentDialAddress {
	if dialAddress == nil {
		return nil
	}
	switch {
	case dialAddress.MachineAnnotation != nil:
		key := dialAddress.MachineAnnotation.Key
		return &api.NodeAgentDialAddress{MachineAnnotation: &api.NodeAgentMachineAnnotationDial{Key: &key}}
	case dialAddress.MachineAddress != nil:
		return &api.NodeAgentDialAddress{MachineAddress: &api.NodeAgentMachineAddressDial{}}
	default:
		return nil
	}
}

func apiNodeAgentSettingsFromDB(settings *db.NodeAgentSettings) *api.NodeAgentSettings {
	if settings == nil {
		return nil
	}
	out := &api.NodeAgentSettings{
		Authentication: apiNodeAgentAuthenticationFromDB(settings.Authentication),
		DialAddress:    apiNodeAgentDialAddressFromDB(settings.DialAddress),
	}
	if out.Authentication == nil && out.DialAddress == nil {
		return nil
	}
	return out
}

func dbNodeAgentAuthenticationFromAPI(authentication *api.NodeAgentAuthentication) *db.NodeAgentAuthentication {
	if authentication == nil {
		return nil
	}
	if authentication.TLSJWT.MetadataService != nil {
		return db.NewNodeAgentSettings(db.NodeAgentTokenSourceMetadataService, *authentication.TLSJWT.MetadataService.BaseURL).Authentication
	}
	return db.NewNodeAgentSettings(db.NodeAgentTokenSourceTokenExchange, "").Authentication
}

func apiNodeAgentAuthenticationFromDB(authentication *db.NodeAgentAuthentication) *api.NodeAgentAuthentication {
	if authentication == nil || authentication.TLSJWT == nil {
		return nil
	}
	out := &api.NodeAgentTLSJWTAuth{}
	switch {
	case authentication.TLSJWT.MetadataService != nil:
		baseURL := authentication.TLSJWT.MetadataService.BaseURL
		out.MetadataService = &api.NodeAgentMetadataServiceAuth{BaseURL: &baseURL}
	case authentication.TLSJWT.TokenExchange != nil:
		out.TokenExchange = &api.NodeAgentTokenExchangeAuth{}
	default:
		return nil
	}
	return &api.NodeAgentAuthentication{TLSJWT: out}
}
