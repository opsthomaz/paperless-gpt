import react from '@vitejs/plugin-react-swc';
import { defineConfig } from 'vite';

export default defineConfig({
    plugins: [react()],
    server: {
        proxy: {
            '/api': {
                target: 'http://localhost:8080', // Ihr Go-Webservice
                // Keep the browser's Host header: the backend refuses
                // state-changing requests whose Origin names another host.
                changeOrigin: false,
                // rewrite: (path) => path.replace(/^\/api/, ''), // Entfernen Sie '/api' aus dem Pfad
            },
        },
    },
});
