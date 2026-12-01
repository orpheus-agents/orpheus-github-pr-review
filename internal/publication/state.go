package publication

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"time"

	bolt "go.etcd.io/bbolt"
)

var publicationsBucket = []byte("publications")

type ReviewRef struct {
	RepositoryID int64
	Number       int64
}

// State stores PRs whose publication may have created a draft on GitHub.
type State struct {
	db *bolt.DB
}

func OpenState(path string) (*State, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	db, err := bolt.Open(path, 0600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		return nil, err
	}
	if err := db.Update(func(tx *bolt.Tx) error {
		_, err := tx.CreateBucketIfNotExists(publicationsBucket)
		return err
	}); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	return &State{db: db}, nil
}

func (s *State) Close() error { return s.db.Close() }

func publicationKey(reviewerID int64, ref ReviewRef) []byte {
	key := binary.BigEndian.AppendUint64(nil, uint64(reviewerID))
	key = binary.BigEndian.AppendUint64(key, uint64(ref.RepositoryID))
	return binary.BigEndian.AppendUint64(key, uint64(ref.Number))
}

func (s *State) record(reviewerID int64, ref ReviewRef) error {
	key := publicationKey(reviewerID, ref)
	return s.db.Update(func(tx *bolt.Tx) error {
		bucket := tx.Bucket(publicationsBucket)
		if bucket.Get(key) != nil {
			return nil
		}
		return bucket.Put(key, []byte{1})
	})
}

func (s *State) remove(reviewerID int64, ref ReviewRef) error {
	key := publicationKey(reviewerID, ref)
	return s.db.Update(func(tx *bolt.Tx) error {
		bucket := tx.Bucket(publicationsBucket)
		if bucket.Get(key) == nil {
			return nil
		}
		return bucket.Delete(key)
	})
}

func (s *State) pending(reviewerID int64) ([]ReviewRef, error) {
	prefix := binary.BigEndian.AppendUint64(nil, uint64(reviewerID))
	var refs []ReviewRef
	err := s.db.View(func(tx *bolt.Tx) error {
		cursor := tx.Bucket(publicationsBucket).Cursor()
		for key, _ := cursor.Seek(prefix); bytes.HasPrefix(key, prefix); key, _ = cursor.Next() {
			if len(key) != 24 {
				return errors.New("invalid publication reference")
			}
			refs = append(refs, ReviewRef{
				RepositoryID: int64(binary.BigEndian.Uint64(key[8:16])),
				Number:       int64(binary.BigEndian.Uint64(key[16:24])),
			})
		}
		return nil
	})
	return refs, err
}
