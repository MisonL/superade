const nextConfig = {
  reactStrictMode: true,
  // API 基址由部署环境注入；本地开发默认 Go server。
  env: { NEXT_PUBLIC_API_BASE: process.env.SUPERADE_API_BASE || "http://127.0.0.1:8080" },
};
export default nextConfig;
