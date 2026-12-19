package security

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"io"
	"os"
)

const encryptedFileChunkSize = 1 << 20

// EncryptFile writes a chunked AES-GCM file. Each chunk has its own random
// nonce, so large backups never need to be loaded into memory.
func EncryptFile(sourcePath, destinationPath string, key []byte) error {
	if len(key) != 32 {
		return fmt.Errorf("file encryption key must be 32 bytes")
	}
	input, err := os.Open(sourcePath)
	if err != nil {
		return err
	}
	defer input.Close()
	output, err := os.OpenFile(destinationPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer output.Close()
	block, err := aes.NewCipher(key)
	if err != nil {
		return err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return err
	}
	if _, err := output.Write([]byte("JURIONA-ENC-1\n")); err != nil {
		return err
	}
	buffer := make([]byte, encryptedFileChunkSize)
	for {
		read, readErr := io.ReadFull(input, buffer)
		if readErr == io.EOF {
			break
		}
		if readErr != nil && readErr != io.ErrUnexpectedEOF {
			return readErr
		}
		nonce := make([]byte, gcm.NonceSize())
		if _, err := rand.Read(nonce); err != nil {
			return err
		}
		ciphertext := gcm.Seal(nil, nonce, buffer[:read], nil)
		if err := writeUint32(output, uint32(len(ciphertext))); err != nil {
			return err
		}
		if _, err := output.Write(nonce); err != nil {
			return err
		}
		if _, err := output.Write(ciphertext); err != nil {
			return err
		}
		if readErr == io.ErrUnexpectedEOF {
			break
		}
	}
	return nil
}

func DecryptFile(sourcePath, destinationPath string, key []byte) error {
	if len(key) != 32 {
		return fmt.Errorf("file encryption key must be 32 bytes")
	}
	input, err := os.Open(sourcePath)
	if err != nil {
		return err
	}
	defer input.Close()
	output, err := os.OpenFile(destinationPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer output.Close()
	header := make([]byte, len("JURIONA-ENC-1\n"))
	if _, err := io.ReadFull(input, header); err != nil {
		return err
	}
	if string(header) != "JURIONA-ENC-1\n" {
		return fmt.Errorf("unsupported encrypted file format")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return err
	}
	for {
		length, err := readUint32(input)
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if length > encryptedFileChunkSize+uint32(gcm.Overhead()) {
			return fmt.Errorf("encrypted chunk is too large")
		}
		nonce := make([]byte, gcm.NonceSize())
		if _, err := io.ReadFull(input, nonce); err != nil {
			return err
		}
		ciphertext := make([]byte, length)
		if _, err := io.ReadFull(input, ciphertext); err != nil {
			return err
		}
		plaintext, err := gcm.Open(nil, nonce, ciphertext, nil)
		if err != nil {
			return err
		}
		if _, err := output.Write(plaintext); err != nil {
			return err
		}
	}
	return nil
}

func writeUint32(w io.Writer, value uint32) error {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], value)
	_, err := w.Write(b[:])
	return err
}
func readUint32(r io.Reader) (uint32, error) {
	var b [4]byte
	if _, err := io.ReadFull(r, b[:]); err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint32(b[:]), nil
}
