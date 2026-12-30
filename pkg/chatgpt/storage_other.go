// Copyright (c) 2026 Ryan McGuinness
// SPDX-License-Identifier: LicenseRef-MITNC-1.0

//go:build !windows

package chatgpt

// The platform's private config file is written with mode 0600.
func protect(data []byte, _ bool) ([]byte, error) { return data, nil }
