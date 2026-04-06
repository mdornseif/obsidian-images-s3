package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/joho/godotenv"
)

var (
	imageExts = map[string]bool{
		".jpg": true, ".jpeg": true, ".png": true, ".gif": true,
		".webp": true, ".bmp": true, ".tiff": true, ".tif": true,
	}
)

func main() {
	_ = godotenv.Load()

	bilderDir := flag.String("dir", "Bilder", "Directory containing images")
	bucket := flag.String("bucket", "f.23.nu", "S3 bucket name")
	prefix := flag.String("prefix", "obsidian/L&F", "S3 key prefix (without trailing slash)")
	webBase := flag.String("web", getEnv("S3_WEB_BASE", "https://files.foxel.org/"), "Web base URL for existence check")
	recursive := flag.Bool("recursive", false, "Walk Bilder subdirectories recursively")
	upload := flag.Bool("upload", false, "Upload missing images to S3")
	progressive := flag.Bool("progressive", false, "Convert JPEGs to progressive when uploading")
	flag.Parse()

	cfg, err := loadS3Config()
	if err != nil {
		fmt.Fprintf(os.Stderr, "config: %v\n", err)
		os.Exit(1)
	}

	client := s3.NewFromConfig(cfg)
	ctx := context.Background()

	processImage := func(imgPath string) {
		relPath, _ := filepath.Rel(*bilderDir, imgPath)
		key, data, err := computeKey(imgPath, *prefix)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", relPath, err)
			return
		}
		s3Exists, err := objectExists(ctx, client, *bucket, key)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", relPath, err)
			return
		}
		s3Status := "missing"
		outputKey := key
		shouldUpload := *upload && (!s3Exists || (*progressive && (strings.HasSuffix(strings.ToLower(imgPath), ".jpg") || strings.HasSuffix(strings.ToLower(imgPath), ".jpeg"))))
		if s3Exists && !shouldUpload {
			s3Status = "exists"
		} else if shouldUpload {
			uploadData := data
			if *progressive && (strings.HasSuffix(strings.ToLower(imgPath), ".jpg") || strings.HasSuffix(strings.ToLower(imgPath), ".jpeg")) {
				progData, err := convertToProgressiveJPEG(imgPath)
				if err != nil {
					fmt.Fprintf(os.Stderr, "%s: progressive conversion failed, using original: %v\n", relPath, err)
				} else {
					uploadData = progData
				}
			}
			contentType := contentTypeForExt(path.Ext(imgPath))
			_, err = client.PutObject(ctx, &s3.PutObjectInput{
				Bucket:      aws.String(*bucket),
				Key:         aws.String(outputKey),
				Body:        bytes.NewReader(uploadData),
				ContentType: aws.String(contentType),
			})
			if err != nil {
				fmt.Fprintf(os.Stderr, "%s: upload failed: %v\n", relPath, err)
				return
			}
			if s3Exists {
				s3Status = "re-encoded"
			} else {
				s3Status = "uploaded"
			}
		}
		webExists := webObjectExists(*webBase, outputKey)
		webStatus := "missing"
		if webExists {
			webStatus = "exists"
		}
		fmt.Printf("%s %s s3=%s web=%s\n", relPath, outputKey, s3Status, webStatus)
	}

	if *recursive {
		err = filepath.WalkDir(*bilderDir, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			ext := strings.ToLower(path.Ext(d.Name()))
			if imageExts[ext] {
				processImage(p)
			}
			return nil
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "walk %q: %v\n", *bilderDir, err)
			os.Exit(1)
		}
		return
	}

	entries, err := os.ReadDir(*bilderDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "read dir %q: %v\n", *bilderDir, err)
		os.Exit(1)
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		ext := strings.ToLower(path.Ext(e.Name()))
		if !imageExts[ext] {
			continue
		}
		processImage(filepath.Join(*bilderDir, e.Name()))
	}
}

func computeKey(imgPath, prefix string) (string, []byte, error) {
	data, err := os.ReadFile(imgPath)
	if err != nil {
		return "", nil, err
	}
	h := sha256.Sum256(data)
	hashStr := hex.EncodeToString(h[:])
	base := strings.TrimSuffix(filepath.Base(imgPath), filepath.Ext(imgPath))
	ext := path.Ext(imgPath)
	key := fmt.Sprintf("%s/%s-%s%s", strings.TrimSuffix(prefix, "/"), base, hashStr, ext)
	return key, data, nil
}

func contentTypeForExt(ext string) string {
	switch strings.ToLower(ext) {
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".bmp":
		return "image/bmp"
	case ".tiff", ".tif":
		return "image/tiff"
	default:
		return "application/octet-stream"
	}
}

var httpClient = &http.Client{Timeout: 10 * time.Second}

func webObjectExists(baseURL, key string) bool {
	baseURL = strings.TrimSuffix(baseURL, "/")
	parts := strings.Split(key, "/")
	encoded := make([]string, len(parts))
	for i, p := range parts {
		encoded[i] = url.PathEscape(p)
	}
	u, err := url.Parse(baseURL + "/" + strings.Join(encoded, "/"))
	if err != nil {
		return false
	}
	resp, err := httpClient.Head(u.String())
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func convertToProgressiveJPEG(imgPath string) ([]byte, error) {
	for _, cmdName := range []string{"magick", "convert"} {
		cmd := exec.Command(cmdName, imgPath, "-interlace", "Plane", "-quality", "90", "jpeg:-")
		out, err := cmd.Output()
		if err != nil {
			continue
		}
		return out, nil
	}
	return nil, fmt.Errorf("magick/convert not found")
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func objectExists(ctx context.Context, client *s3.Client, bucket, key string) (bool, error) {
	_, err := client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		var respErr *awshttp.ResponseError
		if errors.As(err, &respErr) && respErr.ResponseError.HTTPStatusCode() == http.StatusNotFound {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func loadS3Config() (aws.Config, error) {
	accessKey := os.Getenv("S3_ACCESS_KEY_ID")
	secretKey := os.Getenv("S3_SECRET_ACCESS_KEY")
	endpoint := os.Getenv("S3_ENDPOINT")
	region := os.Getenv("S3_REGION")

	if accessKey == "" || secretKey == "" {
		return aws.Config{}, fmt.Errorf("S3_ACCESS_KEY_ID and S3_SECRET_ACCESS_KEY must be set")
	}
	if endpoint == "" {
		endpoint = "http://s3.23.nu:3900"
	}
	if region == "" {
		region = "garage"
	}

	resolver := aws.EndpointResolverWithOptionsFunc(func(service, reg string, opts ...interface{}) (aws.Endpoint, error) {
		if service == s3.ServiceID {
			return aws.Endpoint{
				URL:               endpoint,
				HostnameImmutable: true,
			}, nil
		}
		return aws.Endpoint{}, &aws.EndpointNotFoundError{}
	})

	cfg, err := config.LoadDefaultConfig(context.Background(),
		config.WithRegion(region),
		config.WithEndpointResolverWithOptions(resolver),
		config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(
			accessKey,
			secretKey,
			"",
		)),
	)
	if err != nil {
		return aws.Config{}, err
	}
	return cfg, nil
}
