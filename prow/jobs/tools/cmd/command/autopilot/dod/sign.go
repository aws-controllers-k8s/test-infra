// Copyright Amazon.com Inc. or its affiliates. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License"). You may
// not use this file except in compliance with the License. A copy of the
// License is located at
//
//     http://aws.amazon.com/apache2.0/
//
// or in the "license" file accompanying this file. This file is distributed
// on an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either
// express or implied. See the License for the specific language governing
// permissions and limitations under the License.

package dod

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

// A verdict file is only as trustworthy as whoever wrote it: Verify shows
// that the file, the trailer and the commit agree, not who made the file. A
// dod verdict is authentic only with an Ed25519 signature over its exact
// bytes, made with a key PR code cannot read (the dod job signs).

var (
	ErrSignatureMissing = errors.New("the verdict has no signature")
	ErrSignatureInvalid = errors.New("the verdict's signature is not valid")
)

// ParsePublicKey decodes a base64 (std) 32-byte Ed25519 public key.
func ParsePublicKey(s string) (ed25519.PublicKey, error) {
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s))
	if err != nil {
		return nil, fmt.Errorf("dod public key is not base64: %w", err)
	}
	if len(b) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("dod public key decodes to %d bytes, want 32", len(b))
	}
	return ed25519.PublicKey(b), nil
}

// VerifySignature checks a verdict.sig file (base64 of the signature) against
// the exact verdict bytes.
func VerifySignature(pub ed25519.PublicKey, verdictBytes, sigFile []byte) error {
	s := bytes.TrimSpace(sigFile)
	if len(s) == 0 {
		return ErrSignatureMissing
	}
	sig, err := base64.StdEncoding.DecodeString(string(s))
	if err != nil || len(sig) != ed25519.SignatureSize || len(pub) != ed25519.PublicKeySize {
		return ErrSignatureInvalid
	}
	if !ed25519.Verify(pub, verdictBytes, sig) {
		return ErrSignatureInvalid
	}
	return nil
}
