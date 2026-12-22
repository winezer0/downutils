package downutils

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/schollz/progressbar/v3"

	"github.com/winezer0/slogs"
)

// classifyError 对错误进行分类，返回 DownloadError
func classifyError(err error, statusCode int) error {
	if errors.Is(err, context.Canceled) {
		return DownloadError{Message: fmt.Sprintf("download cancelled: %v", err), Type: ErrDownloadCancelled}
	}
	// 检查是否是 HTTP 状态码错误
	if statusCode >= 400 {
		if statusCode == http.StatusNotFound {
			return DownloadError{
				StatusCode: statusCode,
				Message:    fmt.Sprintf("HTTP %d: resource not found", statusCode),
				Type:       ErrResourceNotFound,
			}
		}
		return DownloadError{
			StatusCode: statusCode,
			Message:    fmt.Sprintf("HTTP %d error", statusCode),
			Type:       "HTTP_ERROR",
		}
	}

	// 检查是否是超时错误
	if os.IsTimeout(err) {
		return DownloadError{
			Message: fmt.Sprintf("timeout: %v", err),
			Type:    ErrTimeout,
		}
	}

	// 检查是否是权限错误
	if os.IsPermission(err) {
		return DownloadError{
			Message: fmt.Sprintf("permission denied: %v", err),
			Type:    ErrPermissionDenied,
		}
	}

	if isDiskFull(err) {
		return DownloadError{Message: fmt.Sprintf("disk full: %v", err), Type: ErrDiskFull}
	}

	// 检查错误信息中是否包含网络相关关键字
	errMsg := strings.ToLower(err.Error())
	if strings.Contains(errMsg, "network") ||
		strings.Contains(errMsg, "connection") ||
		strings.Contains(errMsg, "timeout") ||
		strings.Contains(errMsg, "reset") ||
		strings.Contains(errMsg, "refused") {
		return DownloadError{
			Message: fmt.Sprintf("network error: %v", err),
			Type:    ErrNetworkError,
		}
	}

	// 未知错误，包装为通用错误
	return fmt.Errorf("download error: %w", err)
}

// downloadFile 下载文件，支持context取消、进度条显示和断点续传
func downloadFile(ctx context.Context, client *http.Client, downloadUrl, storePath string, taskConfig *DownloadTaskConfig) error {
	ctx, cancelRead := context.WithCancelCause(ctx)
	defer cancelRead(nil)
	parsedChecksum, checksumErr := resolveChecksum(ctx, client, taskConfig.Checksum, downloadUrl)
	if checksumErr != nil {
		return checksumErr
	}
	taskConfig.resumed = false
	// 创建目标文件的目录(如果不存在)
	if err := os.MkdirAll(filepath.Dir(storePath), 0755); err != nil {
		return fmt.Errorf("failed to create directory: %w", err)
	}

	tempFile := generateTempFileName(storePath, downloadUrl)
	download, err := prepareArchiveResponse(ctx, client, downloadUrl, tempFile, taskConfig.DisableResume)
	if err != nil {
		if ctx.Err() != nil {
			return classifyError(context.Cause(ctx), 0)
		}
		return err
	}
	resp := download.response
	defer resp.Body.Close()
	if taskConfig.ReadIdleTimeout > 0 {
		resp.Body = &idleReadCloser{ReadCloser: resp.Body, timeout: time.Duration(taskConfig.ReadIdleTimeout) * time.Second, cancel: cancelRead}
	}
	downloadedBytes, fileSize := download.offset, download.total
	if taskConfig.MaxSize > 0 && (fileSize > taskConfig.MaxSize || downloadedBytes > taskConfig.MaxSize) {
		return DownloadError{Message: fmt.Sprintf("download size exceeds maximum of %d bytes", taskConfig.MaxSize), Type: ErrMaximumSizeExceeded}
	}
	outFile, err := openArchivePartial(tempFile, downloadUrl, download)
	if err != nil {
		return err
	}
	var downloadSuccess, fileClosed bool
	keepPartial := download.resumable
	defer func() {
		if !fileClosed {
			if err := outFile.Close(); err != nil {
				slogs.Warnf("failed to close file: %v", err)
			}
		}
		if !downloadSuccess && !keepPartial {
			if err := discardPartial(tempFile); err != nil {
				slogs.Warnf("failed to discard invalid partial: %v", err)
			}
		}
	}()
	fileName := filepath.Base(storePath)

	// 根据showProgress选项和文件大小决定使用何种进度显示
	var writer io.Writer = outFile
	var barWrapper *progressbar.ProgressBar
	if taskConfig.ShowProgress && terminalProgressAvailable() {
		if fileSize > 0 {
			// 文件大小已知，使用字节进度条
			barWrapper = createProgressBar(fileSize, fileName)
			writer = io.MultiWriter(outFile, barWrapper)
		} else {
			// 文件大小未知，使用 spinner 动画显示进度
			barWrapper = createSpinner(fileName)
			writer = io.MultiWriter(outFile, barWrapper)
		}
		defer func() {
			if downloadSuccess {
				_ = barWrapper.Finish()
			} else {
				_ = barWrapper.Clear()
			}
		}()
	}
	var callbackWriter *downloadProgressWriter
	if taskConfig.onProgress != nil {
		total := fileSize
		if total < 0 {
			total = 0
		}
		callbackWriter = newDownloadProgressWriter(writer, Progress{
			Module:     taskConfig.module,
			FileName:   fileName,
			Downloaded: downloadedBytes,
			Total:      total,
			TotalKnown: fileSize >= 0,
		}, taskConfig.onProgress)
		writer = callbackWriter
	}

	// 应用下载速度限制
	var reader io.Reader = resp.Body
	if taskConfig.MaxSpeed > 0 {
		reader = NewLimitReaderContext(ctx, resp.Body, taskConfig.MaxSpeed)
	}
	if taskConfig.MaxSize > 0 {
		reader = io.LimitReader(reader, taskConfig.MaxSize-downloadedBytes+1)
	}

	// 复制内容，支持context取消
	if fileSize >= 0 && fileSize-downloadedBytes < math.MaxInt64 {
		reader = io.LimitReader(reader, fileSize-downloadedBytes+1)
	}
	buf := make([]byte, DownloadBufferSize)
	written, err := copyWithContext(ctx, writer, reader, buf)
	if callbackWriter != nil {
		callbackWriter.report()
	}

	// 检查是否是因为context取消导致的错误
	if ctx.Err() != nil {
		return classifyError(context.Cause(ctx), 0)
	}

	// 检查其他错误
	if err != nil {
		return classifyError(err, resp.StatusCode)
	}
	if taskConfig.MaxSize > 0 && written+downloadedBytes > taskConfig.MaxSize {
		keepPartial = false
		return DownloadError{Message: fmt.Sprintf("download size exceeds maximum of %d bytes", taskConfig.MaxSize), Type: ErrMaximumSizeExceeded}
	}

	// 关闭文件，确保内容写入磁盘
	if fileSize >= 0 && written+downloadedBytes != fileSize {
		if written+downloadedBytes > fileSize {
			keepPartial = false
		}
		return DownloadError{Message: errIncompleteDownload, Type: ErrNetworkError}
	}
	if err := outFile.Close(); err != nil {
		return fmt.Errorf("failed to close file: %w", err)
	}
	fileClosed = true

	// 验证文件大小(如果配置了)
	parsedSize := parseCheckSize(taskConfig.CheckSize)
	if parsedSize.Enable {
		match, actualSize, verifyErr := verifyFileSize(tempFile, parsedSize)
		if verifyErr != nil {
			return fmt.Errorf("file size verification failed: %w", verifyErr)
		}
		if !match {
			keepPartial = false
			return DownloadError{
				Message: fmt.Sprintf("file size mismatch: expected %d bytes, got %d bytes", parsedSize.Size, actualSize),
				Type:    ErrChecksumMismatch,
			}
		}
		slogs.Infof("file size verification passed: %d bytes", actualSize)
	}

	// 验证文件校验值(如果配置了)
	if parsedChecksum.Enable {
		match, actual, verifyErr := verifyFileChecksum(tempFile, parsedChecksum)
		if verifyErr != nil {
			return fmt.Errorf("checksum verification failed: %w", verifyErr)
		}
		if !match {
			keepPartial = false
			return DownloadError{
				Message: fmt.Sprintf("checksum mismatch: expected %s:%s, got %s:%s",
					parsedChecksum.Type, parsedChecksum.Value, parsedChecksum.Type, actual),
				Type: ErrChecksumMismatch,
			}
		}
		slogs.Infof("file checksum verification passed: %s:%s", parsedChecksum.Type, actual)
	}

	if ctx.Err() != nil {
		return classifyError(context.Cause(ctx), 0)
	}
	if err := replaceFile(tempFile, storePath); err != nil {
		return fmt.Errorf("failed to replace target file: %w", err)
	}
	downloadSuccess = true
	taskConfig.resumed = download.offset > 0
	if err := discardResumeMetadata(tempFile); err != nil {
		slogs.Warnf("failed to remove completed resume identity: %v", err)
	}
	return nil
}

// generateTempFileName 生成唯一的临时文件名(基于URL哈希，避免不同任务冲突)
func generateTempFileName(storePath, downloadUrl string) string {
	hash := sha256.Sum256([]byte(downloadUrl))
	hashStr := hex.EncodeToString(hash[:8]) // 使用前16位哈希
	return storePath + "." + hashStr + ".download"
}
