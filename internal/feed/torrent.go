package feed

import (
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// InfoHash computes the BitTorrent infohash of a .torrent file: the SHA-1 of
// the bencoded "info" dictionary, taken byte for byte as it appears in the
// file.
func InfoHash(data []byte) (string, error) {
	if len(data) < 2 || data[0] != 'd' {
		return "", errors.New("not a bencoded dictionary")
	}
	pos := 1
	for pos < len(data) && data[pos] != 'e' {
		key, next, err := parseBencodeString(data, pos)
		if err != nil {
			return "", err
		}
		valueStart := next
		valueEnd, err := parseBencodeValue(data, valueStart)
		if err != nil {
			return "", err
		}
		if string(key) == "info" {
			if data[valueStart] != 'd' {
				return "", errors.New("torrent info is not a dictionary")
			}
			sum := sha1.Sum(data[valueStart:valueEnd])
			return hex.EncodeToString(sum[:]), nil
		}
		pos = valueEnd
	}
	return "", errors.New("torrent has no info dictionary")
}

func parseBencodeString(data []byte, pos int) ([]byte, int, error) {
	colon := pos
	for colon < len(data) && data[colon] != ':' {
		if data[colon] < '0' || data[colon] > '9' {
			return nil, 0, fmt.Errorf("invalid bencode string at byte %d", pos)
		}
		colon++
	}
	if colon >= len(data) {
		return nil, 0, errors.New("truncated bencode string")
	}
	length := 0
	for _, r := range data[pos:colon] {
		length = length*10 + int(r-'0')
		if length > len(data) {
			return nil, 0, errors.New("bencode string longer than the file")
		}
	}
	start := colon + 1
	end := start + length
	if end > len(data) {
		return nil, 0, errors.New("truncated bencode string")
	}
	return data[start:end], end, nil
}

// maxBencodeDepth bounds nesting from an untrusted .torrent: a hostile file
// with thousands of nested lists must not exhaust the goroutine stack.
const maxBencodeDepth = 64

func parseBencodeValue(data []byte, pos int) (int, error) {
	return parseBencodeValueDepth(data, pos, 0)
}

func parseBencodeValueDepth(data []byte, pos, depth int) (int, error) {
	if depth > maxBencodeDepth {
		return 0, errors.New("bencode nesting too deep")
	}
	if pos >= len(data) {
		return 0, errors.New("truncated bencode value")
	}
	switch data[pos] {
	case 'i':
		end := pos + 1
		for end < len(data) && data[end] != 'e' {
			end++
		}
		if end >= len(data) {
			return 0, errors.New("truncated bencode integer")
		}
		return end + 1, nil
	case 'l', 'd':
		end := pos + 1
		for end < len(data) && data[end] != 'e' {
			var err error
			if data[pos] == 'd' {
				_, end, err = parseBencodeString(data, end)
				if err != nil {
					return 0, err
				}
			}
			end, err = parseBencodeValueDepth(data, end, depth+1)
			if err != nil {
				return 0, err
			}
		}
		if end >= len(data) {
			return 0, errors.New("truncated bencode container")
		}
		return end + 1, nil
	default:
		_, end, err := parseBencodeString(data, pos)
		return end, err
	}
}

// TorrentInfo is the metadata indexarr reads from a .torrent file. Name and
// Size describe the payload; InfoHash is the SHA-1 of the info dictionary.
type TorrentInfo struct {
	InfoHash string
	Name     string
	Size     int64
	Files    []TorrentFile
}

// TorrentFile is one file inside a multi-file torrent. Single-file torrents
// expose the payload name as their only file.
type TorrentFile struct {
	Path string
	Size int64
}

// ParseTorrent validates a .torrent body and returns its infohash, name and
// total payload size. It accepts multi-file torrents and sums their lengths.
func ParseTorrent(data []byte) (TorrentInfo, error) {
	if len(data) < 2 || data[0] != 'd' {
		return TorrentInfo{}, errors.New("not a bencoded dictionary")
	}
	pos := 1
	infoStart, infoEnd := 0, 0
	for pos < len(data) && data[pos] != 'e' {
		key, next, err := parseBencodeString(data, pos)
		if err != nil {
			return TorrentInfo{}, err
		}
		valueStart := next
		valueEnd, err := parseBencodeValue(data, valueStart)
		if err != nil {
			return TorrentInfo{}, err
		}
		if string(key) == "info" {
			if data[valueStart] != 'd' {
				return TorrentInfo{}, errors.New("torrent info is not a dictionary")
			}
			infoStart, infoEnd = valueStart, valueEnd
		}
		pos = valueEnd
	}
	if infoStart == 0 || infoEnd <= infoStart {
		return TorrentInfo{}, errors.New("torrent has no info dictionary")
	}
	sum := sha1.Sum(data[infoStart:infoEnd])
	meta := TorrentInfo{InfoHash: hex.EncodeToString(sum[:])}
	pos = infoStart + 1
	for pos < infoEnd && data[pos] != 'e' {
		key, next, err := parseBencodeString(data, pos)
		if err != nil {
			return TorrentInfo{}, err
		}
		valueStart := next
		valueEnd, err := parseBencodeValue(data, valueStart)
		if err != nil {
			return TorrentInfo{}, err
		}
		switch string(key) {
		case "name":
			name, _, nameErr := parseBencodeString(data, valueStart)
			if nameErr != nil {
				return TorrentInfo{}, nameErr
			}
			meta.Name = strings.TrimSpace(string(name))
		case "length":
			size, sizeErr := bencodeInt(data, valueStart)
			if sizeErr != nil {
				return TorrentInfo{}, sizeErr
			}
			meta.Size = size
		case "files":
			files, size, sizeErr := bencodeFiles(data, valueStart)
			if sizeErr != nil {
				return TorrentInfo{}, sizeErr
			}
			meta.Files = files
			meta.Size = size
		}
		pos = valueEnd
	}
	if len(meta.Files) == 0 && meta.Name != "" && meta.Size > 0 {
		meta.Files = []TorrentFile{{Path: meta.Name, Size: meta.Size}}
	}
	return meta, nil
}

func bencodeInt(data []byte, pos int) (int64, error) {
	if pos >= len(data) || data[pos] != 'i' {
		return 0, errors.New("bencode integer expected")
	}
	end := pos + 1
	for end < len(data) && data[end] != 'e' {
		end++
	}
	if end >= len(data) {
		return 0, errors.New("truncated bencode integer")
	}
	value, err := strconv.ParseInt(string(data[pos+1:end]), 10, 64)
	if err != nil {
		return 0, errors.New("invalid bencode integer")
	}
	return value, nil
}

func bencodeFiles(data []byte, pos int) ([]TorrentFile, int64, error) {
	if pos >= len(data) || data[pos] != 'l' {
		return nil, 0, errors.New("torrent files is not a list")
	}
	var files []TorrentFile
	total := int64(0)
	pos++
	for pos < len(data) && data[pos] != 'e' {
		if data[pos] != 'd' {
			return nil, 0, errors.New("torrent file entry is not a dictionary")
		}
		entryStart := pos
		entryEnd, err := parseBencodeValue(data, pos)
		if err != nil {
			return nil, 0, err
		}
		var length int64
		var path string
		inner := entryStart + 1
		for inner < entryEnd-1 && data[inner] != 'e' {
			key, next, keyErr := parseBencodeString(data, inner)
			if keyErr != nil {
				return nil, 0, keyErr
			}
			valueStart := next
			valueEnd, valueErr := parseBencodeValue(data, valueStart)
			if valueErr != nil {
				return nil, 0, valueErr
			}
			switch string(key) {
			case "length":
				if length, err = bencodeInt(data, valueStart); err != nil {
					return nil, 0, err
				}
			case "path", "path.utf-8":
				parts, pathErr := bencodeStringList(data, valueStart)
				if pathErr != nil {
					return nil, 0, pathErr
				}
				if string(key) == "path" || path == "" {
					path = strings.Join(parts, "/")
				}
			}
			inner = valueEnd
		}
		if path != "" {
			files = append(files, TorrentFile{Path: path, Size: length})
			total += length
		}
		pos = entryEnd
	}
	if pos >= len(data) {
		return nil, 0, errors.New("truncated torrent files list")
	}
	return files, total, nil
}

func bencodeStringList(data []byte, pos int) ([]string, error) {
	if pos >= len(data) || data[pos] != 'l' {
		return nil, errors.New("torrent file path is not a list")
	}
	var out []string
	pos++
	for pos < len(data) && data[pos] != 'e' {
		value, next, err := parseBencodeString(data, pos)
		if err != nil {
			return nil, err
		}
		out = append(out, string(value))
		pos = next
	}
	if pos >= len(data) {
		return nil, errors.New("truncated torrent file path")
	}
	return out, nil
}
