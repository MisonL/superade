import type { Metadata } from "next";
import "./globals.css";

export const metadata: Metadata = {
  title: "SuperADE · AI 数字员工协作",
  description: "SuperADE 个人档 Web 最小闭环",
};

export default function RootLayout({ children }: { children: React.ReactNode }) {
  return (
    <html lang="zh-CN">
      <body>{children}</body>
    </html>
  );
}
