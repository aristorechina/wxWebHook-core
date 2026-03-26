package wechat

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
)

func encryptAESECB(input, key []byte) []byte {
	block, err := aes.NewCipher(key)
	if err != nil {
		panic(err)
	}
	padded := pkcs7Pad(input, block.BlockSize())
	output := make([]byte, len(padded))
	for start := 0; start < len(padded); start += block.BlockSize() {
		block.Encrypt(output[start:start+block.BlockSize()], padded[start:start+block.BlockSize()])
	}
	return output
}

func pkcs7Pad(input []byte, blockSize int) []byte {
	padding := blockSize - (len(input) % blockSize)
	return append(input, bytes.Repeat([]byte{byte(padding)}, padding)...)
}

func cipherSize(plaintextSize int) int {
	block, _ := aes.NewCipher(make([]byte, 16))
	return len(pkcs7Pad(make([]byte, plaintextSize), block.BlockSize()))
}

var _ cipher.Block
