package server

import "context"

// syncTaskReportQuestions 保留为纯无操作钩子（2.0 架构已彻底移除主仓 delivery_report.md 磁盘写入，所有问答均以 SQLite API 为唯一真值）。
func (s *Server) syncTaskReportQuestions(_ context.Context, _ string) (string, error) {
	return "", nil
}
