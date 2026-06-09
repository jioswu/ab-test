package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/360EntSecGroup-Skylar/excelize"
	"github.com/gin-gonic/gin"
	parse "github.com/thesixonenine/parse-curl"
)

// RequestConfig 使用 binding 标签实现自动解析
type RequestConfig struct {
	CurlText     string   `form:"curl_text" binding:"required"`
	TotalRequest int      `form:"total_request" binding:"required,min=1"`
	QPS          int      `form:"qps" binding:"required,min=1"`
	ProxyList    []string `form:"proxy_list[]"`
}

type RequestResult struct {
	Index      int    `json:"index"`
	StatusCode int    `json:"status_code"`
	Duration   string `json:"duration"`
	Body       string `json:"body"`
	Error      string `json:"error"`
}

// taskCache 用于存储多用户的压测结果，Key 为 TaskID，Value 为 []RequestResult
var taskCache sync.Map

func main() {
	r := gin.Default()

	r.LoadHTMLGlob("templates/*")
	r.Static("/static", "./static")

	r.GET("/", func(c *gin.Context) {
		c.HTML(http.StatusOK, "index.html", nil)
	})

	r.POST("/run", func(c *gin.Context) {
		var form RequestConfig
		// 1. 优雅绑定参数并校验
		if err := c.ShouldBind(&form); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "参数错误: " + err.Error()})
			return
		}

		reqInfo, err := parse.Parse(form.CurlText)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "cURL解析失败: " + err.Error()})
			return
		}

		// 2. 预热 HTTP Client 池 (复用 TCP 连接)
		clients := make([]*http.Client, 0)
		if len(form.ProxyList) > 0 {
			for _, proxyStr := range form.ProxyList {
				client, err := buildHTTPClient(proxyStr)
				if err != nil {
					c.JSON(http.StatusBadRequest, gin.H{"error": "代理初始化失败: " + err.Error()})
					return
				}
				clients = append(clients, client)
			}
		} else {
			// 默认直连客户端
			clients = append(clients, &http.Client{Timeout: 10 * time.Second})
		}

		// 3. 预分配结果切片 (无锁并发赋值的关键)
		resultList := make([]RequestResult, form.TotalRequest)
		var wg sync.WaitGroup
		ticker := time.NewTicker(time.Second / time.Duration(form.QPS))
		defer ticker.Stop()

		// 捕获客户端断开连接的 Context
		ctx := c.Request.Context()
		clientCount := len(clients)

		// 4. 并发发流
		for i := 0; i < form.TotalRequest; i++ {
			select {
			case <-ctx.Done():
				// 如果前端用户关闭了网页，提前终止发流
				goto FinishTest
			case <-ticker.C:
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					start := time.Now()

					// 轮询选择 Client
					client := clients[idx%clientCount]

					// 执行单次请求
					status, body, errStr := doRequest(ctx, client, reqInfo)

					// 按索引赋值，不需要加锁 (Thread-Safe)
					resultList[idx] = RequestResult{
						Index:      idx,
						StatusCode: status,
						Duration:   time.Since(start).String(),
						Body:       truncate(body, 512), //这里限制了 512 个字符
						Error:      errStr,
					}
				}(i)
			}
		}

	FinishTest:
		wg.Wait()

		// 5. 生成唯一的 TaskID 并存入缓存
		taskID := strconv.FormatInt(time.Now().UnixNano(), 10)
		taskCache.Store(taskID, resultList)

		// 10 分钟后自动清理内存缓存，防止内存泄漏
		time.AfterFunc(10*time.Minute, func() {
			taskCache.Delete(taskID)
		})

		// 6. 将 TaskID 通过 Header 传给前端，供后续导出使用
		c.Header("X-Task-ID", taskID)
		c.JSON(http.StatusOK, resultList)
	})

	r.GET("/export/json", func(c *gin.Context) {
		taskID := c.Query("task_id")
		if taskID == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "缺失 task_id 参数"})
			return
		}

		// 从并发安全的 sync.Map 缓存中读取结果
		val, exists := taskCache.Load(taskID)
		if !exists {
			c.JSON(http.StatusNotFound, gin.H{"error": "任务已过期或不存在"})
			return
		}
		filename := fmt.Sprintf("压测结果-%s.json", time.Now().Format("20060102-150405"))
		// 设置 Header 强制浏览器作为附件下载
		c.Header("Content-Disposition", `attachment; filename="`+filename+`"`)
		c.JSON(http.StatusOK, val)
	})

	r.GET("/export/excel", func(c *gin.Context) {
		taskID := c.Query("task_id")
		if taskID == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "缺失 task_id 参数"})
			return
		}

		// 从缓存中读取当前用户的压测结果
		val, exists := taskCache.Load(taskID)
		if !exists {
			c.JSON(http.StatusNotFound, gin.H{"error": "任务已过期或不存在"})
			return
		}
		resultList := val.([]RequestResult)

		f := excelize.NewFile()
		f.SetSheetName("Sheet1", "Results")
		// 设置表头
		headers := []string{"Index", "Status Code", "Duration", "Body", "Error"}
		for i, h := range headers {
			col := string(rune('A' + i))
			f.SetCellValue("Results", col+"1", h)
		}

		// 写入数据
		for i, r := range resultList {
			row := strconv.Itoa(i + 2)
			f.SetCellValue("Results", "A"+row, r.Index)
			f.SetCellValue("Results", "B"+row, r.StatusCode)
			f.SetCellValue("Results", "C"+row, r.Duration)
			f.SetCellValue("Results", "D"+row, r.Body)
			f.SetCellValue("Results", "E"+row, r.Error)
		}

		c.Header("Content-Type", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet")
		filename := fmt.Sprintf("压测结果-%s.xlsx", time.Now().Format("20060102-150405"))
		c.Header("Content-Disposition", `attachment; filename="`+filename+`"`)
		_ = f.Write(c.Writer)
	})

	fmt.Println("Server running on http://0.0.0.0:583")
	r.Run(":583")
}

// doRequest 处理单次 HTTP 请求的底层逻辑
func doRequest(ctx context.Context, client *http.Client, reqInfo *parse.Request) (int, string, string) {
	bodyReader := bytes.NewReader([]byte(reqInfo.Body))
	req, err := http.NewRequestWithContext(ctx, reqInfo.Method, reqInfo.Url, bodyReader)
	if err != nil {
		return 0, "", "构建请求失败: " + err.Error()
	}

	for k, v := range reqInfo.Header {
		req.Header.Set(k, v)
	}

	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err.Error()
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body), ""
}

func truncate(str string, max int) string {
	if len(str) > max {
		return str[:max] + "..."
	}
	return str
}

// buildHTTPClient 构建支持代理的复用型 Client
func buildHTTPClient(proxyStr string) (*http.Client, error) {
	transport := &http.Transport{
		MaxIdleConns:        100,              // 最大空闲连接数
		MaxIdleConnsPerHost: 100,              // 每个 Host 的最大空闲连接数 (非常重要，用于压测)
		IdleConnTimeout:     90 * time.Second, // 空闲连接超时时间
	}

	if proxyStr != "" {
		proxyURL, err := url.Parse(proxyStr)
		if err != nil {
			return nil, fmt.Errorf("无效代理: %s", err)
		}
		transport.Proxy = http.ProxyURL(proxyURL)
	}

	return &http.Client{
		Transport: transport,
		Timeout:   10 * time.Second,
	}, nil
}
