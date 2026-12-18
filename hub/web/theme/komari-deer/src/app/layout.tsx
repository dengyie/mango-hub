import type { Metadata } from "next";
import "@/global.css";
import { Providers } from "@/components/providers";
import NavBar from "@/components/NavBar";
import Footer from "@/components/Footer";
import RemainingValueCalculator from "@/components/RemainingValueCalculator";

export const metadata: Metadata = {
  title: "Mango Hub",
  description: "Mango Hub server monitoring dashboard.",
  manifest: "/manifest.json",
  icons: {
    icon: [
      { url: "/favicon.ico?v=20261219", type: "image/x-icon" },
    ],
    apple: [
      { url: "/assets/apple-touch-icon.png?v=20261219", sizes: "180x180", type: "image/png" },
    ],
  },
};

export default function RootLayout({
  children,
}: Readonly<{
  children: React.ReactNode;
}>) {
  return (
    <html lang="en" suppressHydrationWarning>
      <body className="antialiased bg-background text-foreground min-h-screen flex flex-col transition-colors duration-300">
        <Providers>
          <NavBar />
          <main className="flex-1 py-4 md:py-12">
            {children}
          </main>
          <Footer />
          <RemainingValueCalculator />
        </Providers>
      </body>
    </html>
  );
}
