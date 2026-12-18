package relay

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

type credential struct {
	ClientID, Access, Refresh string
	Expires                   time.Time
}

type Upstream struct {
	config     Server
	client     *http.Client
	file       string
	aead       cipher.AEAD
	binding    []byte
	background sync.WaitGroup
}

func (u *Upstream) Wait() { u.background.Wait() }

func Open(cfg Server, dir string, key []byte, client *http.Client) (*Upstream, error) {
	if len(key) != 32 {
		return nil, errors.New("expected 32-byte encryption key")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	grantConfig := cfg
	grantConfig.ElicitationProbe = false
	binding, err := json.Marshal(grantConfig)
	if err != nil {
		return nil, err
	}
	return &Upstream{config: cfg, client: client, file: filepath.Join(dir, cfg.ID+".enc"), aead: aead, binding: binding}, nil
}

func (u *Upstream) lock(ctx context.Context) (*os.File, error) {
	f, err := os.OpenFile(u.file+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	for {
		if ctx.Err() != nil {
			_ = f.Close()
			return nil, ctx.Err()
		}
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			_ = f.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func (u *Upstream) load() (credential, error) {
	data, err := os.ReadFile(u.file)
	if err != nil {
		return credential{}, err
	}
	plain, err := u.aead.Open(nil, nil, data, u.binding)
	if err != nil {
		return credential{}, err
	}
	var c credential
	err = json.Unmarshal(plain, &c)
	return c, err
}

func (u *Upstream) save(c credential) error {
	data, err := json.Marshal(c)
	if err != nil {
		return err
	}
	sealed := u.aead.Seal(nil, nil, data, u.binding)
	f, err := os.CreateTemp(filepath.Dir(u.file), ".grant-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	_, err = f.Write(sealed)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = os.Rename(f.Name(), u.file); err != nil {
		return err
	}
	return u.syncDir()
}

func (u *Upstream) syncDir() error {
	dir, err := os.Open(filepath.Dir(u.file))
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return dir.Sync()
}
