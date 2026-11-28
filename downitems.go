package downutils

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/winezer0/slogs"
)

// CheckDuplicatePaths 检查配置中是否存在重复的保存路径
func CheckDuplicatePaths(config DownConfig, outputForce string) {
	pathMap := make(map[string]string) // path -> module name

	for groupName, items := range config {
		for _, item := range items {
			storePath := GetDownItemFinalPath(item.FileName, item.StorageDir, outputForce)

			// 检查是否已存在相同路径
			if existingModule, exists := pathMap[storePath]; exists {
				slogs.Warnf("duplicate save path detected: %s (used by both '%s' and '%s' in group '%s')",
					storePath, existingModule, item.Module, groupName)
			} else {
				pathMap[storePath] = item.Module
			}
		}
	}
}

// ProcessDownItems 处理配置组，返回每个任务的详细信息
func ProcessDownItems(client *http.Client, items []DownItem, downOptions *DownOptions) []TaskInfo {
	return processDownItems(context.Background(), client, items, downOptions)
}

func processDownItems(ctx context.Context, client *http.Client, items []DownItem, downOptions *DownOptions) []TaskInfo {
	if downOptions == nil {
		downOptions = NewDefaultDownOptions()
	}
	if err := validateDownloadOptions(downOptions); err != nil || client == nil {
		message := "HTTP client must not be nil"
		if err != nil {
			message = err.Error()
		}
		results := make([]TaskInfo, len(items))
		for i, item := range items {
			results[i] = cancelledTask(item, downOptions, message)
			results[i].Status = TaskStatusConfigErr
		}
		return results
	}

	// 预分配切片容量，避免多次扩容
	taskInfos := make([]TaskInfo, 0, len(items))

	// 如果并发数为1，使用串行下载
	if downOptions.MaxConcurrent <= 1 {
		for _, item := range items {
			taskInfo := processSingleItem(ctx, client, item, downOptions)
			taskInfos = append(taskInfos, taskInfo)
		}
		return taskInfos
	}

	// 并发下载
	var (
		mu      sync.Mutex
		wg      sync.WaitGroup
		sem     = make(chan struct{}, downOptions.MaxConcurrent)
		results = make([]TaskInfo, len(items))
	)

scheduling:
	for i, item := range items {
		if ctx.Err() != nil {
			for j := i; j < len(items); j++ {
				results[j] = cancelledTask(items[j], downOptions, ctx.Err().Error())
			}
			break
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			for j := i; j < len(items); j++ {
				results[j] = cancelledTask(items[j], downOptions, ctx.Err().Error())
			}
			break scheduling
		}
		wg.Add(1)

		go func(idx int, it DownItem) {
			defer wg.Done()
			defer func() { <-sem }() // 释放信号量

			taskInfo := processSingleItem(ctx, client, it, downOptions)
			mu.Lock()
			results[idx] = taskInfo
			mu.Unlock()
		}(i, item)
	}

	wg.Wait()

	// 按原始顺序收集结果
	for _, taskInfo := range results {
		taskInfos = append(taskInfos, taskInfo)
	}

	return taskInfos
}

// processSingleItem 处理单个下载项
func processSingleItem(parentCtx context.Context, client *http.Client, item DownItem, downOptions *DownOptions) TaskInfo {
	if parentCtx.Err() != nil {
		return cancelledTask(item, downOptions, parentCtx.Err().Error())
	}
	// 确定最终存储目录，优先级：OutputForce > StorageDir
	storePath := GetDownItemFinalPath(item.FileName, item.StorageDir, downOptions.OutputForce)

	// 检查文件是否存在
	fileExists := fileExists(storePath)

	// 如果强制更新，则忽略更新策略，直接下载
	if downOptions.UpdateForce {
		slogs.Infof("force update enabled for %s", item.FileName)
	} else {
		// 获取文件修改时间
		fileModTime := GetFileModTime(storePath)

		// 根据更新策略判断是否需要更新
		needsUpdate := ParseKeepUpdated(item.KeepUpdated, fileModTime)

		// 如果文件已存在且不需要更新，则跳过
		if fileExists && !needsUpdate {
			slogs.Infof("file %s already exists and does not need update, skipping", item.FileName)
			return TaskInfo{
				Module:      item.Module,
				FileName:    item.FileName,
				StoragePath: storePath,
				Status:      TaskStatusSkipped,
			}
		}
	}

	// 创建目录
	if err := makeDirs(storePath, true); err != nil {
		slogs.Errorf("directory [%s] initialization failed: %v", item.FileName, err)
		return TaskInfo{
			Module:      item.Module,
			FileName:    item.FileName,
			StoragePath: storePath,
			Status:      TaskStatusConfigErr,
			ErrorMsg:    fmt.Sprintf("directory initialization failed: %v", err),
		}
	}

	slogs.Infof("starting download %s...", item.Module)

	// 初始化任务信息
	taskInfo := TaskInfo{
		Module:      item.Module,
		FileName:    item.FileName,
		StoragePath: storePath,
		Status:      TaskStatusFailed,
	}

	success := false
	allUrlsNotFound := true
	hasTriedUrls := false

	// 尝试从每个URL下载
	for _, url := range item.DownloadURLs {
		if parentCtx.Err() != nil {
			return cancelledTask(item, downOptions, parentCtx.Err().Error())
		}
		// 处理GitHub URL
		downloadURL := url
		if strings.Contains(url, "github.com") && strings.Contains(url, "/blob/") {
			downloadURL = convertGitHubURL(url)
			slogs.Debugf("converted GitHub URL: %s -> %s", url, downloadURL)
		}
		releaseResolved := false
		releaseDigest := ""

		hasTriedUrls = true
		urlFailed404 := false

		// 尝试下载，支持重试
	retryLoop:
		for attempt := 1; attempt <= downOptions.MaxRetries; attempt++ {
			if parentCtx.Err() != nil {
				return cancelledTask(item, downOptions, parentCtx.Err().Error())
			}
			if attempt > 1 {
				slogs.Infof("retry %d downloading...", attempt)
			} else {
				slogs.Infof("downloading %s...", downloadURL)
			}

			// 创建带超时的context
			ctx, cancel := context.WithTimeout(parentCtx, time.Duration(downOptions.IdleTimeout)*time.Second)
			if !releaseResolved {
				resolvedAsset, isGitHubRelease, resolveErr := resolveGitHubLatestURL(ctx, client, url)
				if resolveErr != nil {
					cancel()
					var downloadErr DownloadError
					taskInfo.ErrorMsg = resolveErr.Error()
					if errors.As(resolveErr, &downloadErr) {
						switch downloadErr.Type {
						case ErrResourceNotFound:
							urlFailed404 = true
							break retryLoop
						case ErrDownloadCancelled:
							return taskInfo
						}
					}
					if !retryableGitHubReleaseError(resolveErr) {
						break retryLoop
					}
					if attempt < downOptions.MaxRetries {
						waitTime := time.Duration(attempt) * 2 * time.Second
						slogs.Infof("waiting %v before retrying GitHub release lookup...", waitTime)
						select {
						case <-time.After(waitTime):
							continue
						case <-parentCtx.Done():
							taskInfo.ErrorMsg = fmt.Sprintf("GitHub release lookup cancelled: %v", parentCtx.Err())
							allUrlsNotFound = false
							break retryLoop
						}
					}
					break retryLoop
				}
				if isGitHubRelease {
					downloadURL = resolvedAsset.DownloadURL
					releaseDigest = resolvedAsset.Digest
				}
				releaseResolved = true
			}

			// 执行下载
			taskConfig := &DownloadTaskConfig{
				ReadIdleTimeout: downOptions.ReadIdleTimeout,
				module:          item.Module,
				DisableResume:   downOptions.DisableResume,
				Checksum:        item.Checksum,
				CheckSize:       item.CheckSize,
				MaxSize:         item.MaxSize,
				ShowProgress:    downOptions.ShowProgress,
				onProgress:      downOptions.OnProgress,
				MaxSpeed:        downOptions.MaxSpeed,
			}
			if taskConfig.Checksum == "" {
				taskConfig.Checksum = releaseDigest
			}
			if err := downloadFile(ctx, client, downloadURL, storePath, taskConfig); err != nil {
				cancel()

				// 对错误进行分类
				var downloadErr DownloadError
				taskInfo.ErrorMsg = err.Error()
				slogs.Warnf("attempt %d/%d failed for %s: %v", attempt, downOptions.MaxRetries, item.Module, err)

				if errors.As(err, &downloadErr) {
					switch downloadErr.Type {
					case ErrResourceNotFound:
						slogs.Warnf("resource not found (404) for URL: %s", downloadURL)
						urlFailed404 = true
						taskInfo.ErrorMsg = fmt.Sprintf("resource not found (404): %s", downloadURL)
						break retryLoop

					case ErrDownloadCancelled:
						return taskInfo

					case ErrTimeout:
						slogs.Warnf("timeout error for URL: %s", downloadURL)

					case ErrNetworkError:
						slogs.Warnf("network error for URL: %s", downloadURL)

					case ErrDiskFull:
						slogs.Errorf("disk full, cannot download to %s", storePath)
						allUrlsNotFound = false
						break retryLoop

					case ErrPermissionDenied:
						slogs.Errorf("permission denied for path: %s", storePath)
						allUrlsNotFound = false
						break retryLoop

					case ErrMaximumSizeExceeded:
						taskInfo.ErrorMsg = err.Error()
						allUrlsNotFound = false
						break retryLoop

					case ErrChecksumMismatch:
						slogs.Warnf("checksum/size verification failed for URL: %s", downloadURL)
					case ErrChecksumSourceFailed:
						slogs.Warnf("checksum source failed for %s: %s", item.Module, taskInfo.ErrorMsg)

					default:
						slogs.Warnf("unknown error type: %s", downloadErr.Type)
					}
				}

				// 如果不是最后一次尝试，则等待后重试
				if attempt < downOptions.MaxRetries {
					waitTime := time.Duration(attempt) * 2 * time.Second
					slogs.Infof("waiting %v before retry...", waitTime)
					select {
					case <-time.After(waitTime):
					case <-parentCtx.Done():
						slogs.Warnf("retry wait cancelled: %v", parentCtx.Err())
						taskInfo.ErrorMsg = fmt.Sprintf("retry wait cancelled: %v", parentCtx.Err())
						allUrlsNotFound = false
						break retryLoop
					}
					continue
				}
				break
			} else {
				cancel()
				slogs.Infof("successfully downloaded %s to %s", item.Module, storePath)
				taskInfo.Status = TaskStatusSuccess
				taskInfo.DownloadURL = downloadURL
				taskInfo.ErrorMsg = ""
				taskInfo.Resumed = taskConfig.resumed
				success = true
				allUrlsNotFound = false
				break retryLoop
			}
		}

		if success {
			break
		}
		if urlFailed404 {
			continue
		}
		allUrlsNotFound = false
	}

	if !success {
		if allUrlsNotFound && hasTriedUrls {
			slogs.Warnf("all URLs returned 404 for %s, please check the URLs in the configuration file", item.Module)
			if taskInfo.ErrorMsg == "" {
				taskInfo.ErrorMsg = "all URLs returned 404"
			}
		} else {
			slogs.Errorf("all download sources failed, unable to download %s", item.Module)
			if taskInfo.ErrorMsg == "" {
				taskInfo.ErrorMsg = "all download sources failed"
			}
		}
	}

	return taskInfo
}

func cancelledTask(item DownItem, options *DownOptions, message string) TaskInfo {
	return TaskInfo{Module: item.Module, FileName: item.FileName,
		StoragePath: GetDownItemFinalPath(item.FileName, item.StorageDir, options.OutputForce),
		Status:      TaskStatusFailed, ErrorMsg: message}
}
