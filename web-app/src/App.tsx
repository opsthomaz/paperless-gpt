import React from 'react';
import { Navigate, Route, BrowserRouter as Router, Routes, useLocation } from 'react-router-dom';
import Sidebar from './components/Sidebar';
import ErrorBoundary from './components/ui/ErrorBoundary';
import DocumentProcessor from './DocumentProcessor';
import OCR from './OCR';
import History from './History';
import Settings from './components/Settings';
import AdhocAnalysis from './AdhocAnalysis';
import Workflows from './Workflows';

// One page failing to render must not take the sidebar and the other pages
// with it. The boundary starts afresh on every navigation.
const PageErrorBoundary: React.FC<{ children: React.ReactNode }> = ({ children }) => {
  const location = useLocation();
  return <ErrorBoundary resetKey={location.pathname}>{children}</ErrorBoundary>;
};

const App: React.FC = () => {
  // Keep the base path (path prefix from reverse-proxy) and remove the app path,
  // convert "/" to "" so Router basename is empty at root.
  const rawBasename = window.location.pathname.replace(/(\/[^/]+)$/, "/");
  const basename = rawBasename === "/" ? "" : rawBasename;
  return (
    <Router basename={basename}>
      <div className="flex h-full">
        <Sidebar />
        <main className="flex-1 overflow-y-auto">
          <PageErrorBoundary>
          <Routes>
            <Route path="/" element={<DocumentProcessor />} />
            <Route path="/adhoc-analysis" element={<AdhocAnalysis />} />
            {/* Tabs live in a query param (?tab=activity) — a nested path would
                break the relative asset base used for reverse-proxy prefixes. */}
            <Route path="/ocr" element={<OCR />} />
            {/* Historical route: OCR shipped as "experimental" for a long time. */}
            <Route path="/experimental-ocr" element={<Navigate to="/ocr" replace />} />
            <Route path="/history" element={<History />} />
            <Route path="/settings" element={<Settings />} />
            <Route path="/workflows" element={<Workflows />} />
          </Routes>
          </PageErrorBoundary>
        </main>
      </div>
    </Router>
  );
};

export default App;
