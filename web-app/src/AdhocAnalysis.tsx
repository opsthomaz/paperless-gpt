import React, { useCallback, useState, useEffect } from 'react';
import axios from 'axios';
import { apiErrorMessage } from './apiError';
import { Document } from './DocumentProcessor';
import DocumentsToProcess from './components/DocumentsToProcess';
import NoDocuments from './components/NoDocuments';

const AdhocAnalysis: React.FC = () => {
  const [documents, setDocuments] = useState<Document[]>([]);
  const [filterTag, setFilterTag] = useState<string | null>(null);
  const [selectedDocuments, setSelectedDocuments] = useState<number[]>([]);
  const [prompt, setPrompt] = useState('');
  const [originalPrompt, setOriginalPrompt] = useState('');
  const [analysisResult, setAnalysisResult] = useState('');
  const [error, setError] = useState('');
  const [processing, setProcessing] = useState(false);
  const [loading, setLoading] = useState(true);
  // A failed load is not "no documents": the two must look different.
  const [loadError, setLoadError] = useState('');
  const [promptError, setPromptError] = useState('');

  const fetchDocuments = useCallback(async () => {
    try {
      setLoading(true);
      setLoadError('');
      const [documentsRes, filterTagRes] = await Promise.all([
        axios.get<Document[]>('./api/documents'),
        axios.get<{ tag: string }>('./api/filter-tag'),
      ]);
      const loaded = documentsRes.data || [];
      setDocuments(loaded);
      setFilterTag(filterTagRes.data.tag);
      // Documents that left the queue cannot stay selected.
      const present = new Set(loaded.map((doc) => doc.id));
      setSelectedDocuments((prev) => prev.filter((id) => present.has(id)));
    } catch (err) {
      console.error(err);
      setLoadError(apiErrorMessage(err, 'Could not load the documents.'));
    } finally {
      setLoading(false);
    }
  }, []);

  const fetchPromptTemplate = useCallback(async () => {
    try {
      setPromptError('');
      const res = await axios.get<{[key: string]: string}>('./api/prompts');
      const defaultPrompt = res.data['adhoc-analysis_prompt.tmpl'] || '';
      setPrompt(defaultPrompt);
      setOriginalPrompt(defaultPrompt);
    } catch (err) {
      console.error(err);
      setPromptError(apiErrorMessage(err, 'Could not load the default prompt.'));
    }
  }, []);

  useEffect(() => {
    fetchDocuments();
    fetchPromptTemplate();
  }, [fetchDocuments, fetchPromptTemplate]);

  const handleSelectDocument = (docId: number) => {
    setSelectedDocuments((prev) =>
      prev.includes(docId)
        ? prev.filter((id) => id !== docId)
        : [...prev, docId]
    );
  };

  const handleSelectAll = () => {
    setSelectedDocuments(documents.map((doc) => doc.id));
  };

  const handleSelectNone = () => {
    setSelectedDocuments([]);
  };

  const handleStartAnalysis = async () => {
    try {
      setProcessing(true);
      setError('');
      setAnalysisResult('');
      const res = await axios.post<{result: string}>('./api/analyze-documents', {
        document_ids: selectedDocuments,
        prompt,
      });
      setAnalysisResult(res.data.result);
    } catch (err: unknown) {
      console.error(err);
      setError(apiErrorMessage(err, 'The analysis failed.'));
    } finally {
      setProcessing(false);
    }
  };

  return (
    <div className="p-6">
      <h1 className="text-3xl font-bold mb-6">Ad-hoc Analysis</h1>

      <div className="mb-6">
        <div className="flex justify-between items-center mb-4">
            <h2 className="text-2xl font-semibold text-gray-700 dark:text-gray-200">Documents to Analyze</h2>
            <div className="flex space-x-2">
                <button type="button" onClick={handleSelectAll} className="bg-gray-200 dark:bg-gray-600 px-4 py-2 rounded-sm">Select All</button>
                <button type="button" onClick={handleSelectNone} className="bg-gray-200 dark:bg-gray-600 px-4 py-2 rounded-sm">Select None</button>
            </div>
        </div>
        {loading ? (
          <p role="status">Loading documents...</p>
        ) : loadError ? (
          <div role="alert" className="rounded-sm border border-red-400 bg-red-50 p-4 text-red-700 dark:bg-gray-800 dark:text-red-400">
            <p>{loadError}</p>
            <button
              type="button"
              onClick={fetchDocuments}
              className="mt-3 rounded-sm bg-gray-200 px-4 py-2 text-gray-800 dark:bg-gray-600 dark:text-gray-100"
            >
              Try again
            </button>
          </div>
        ) : documents.length === 0 ? (
          <NoDocuments
            filterTag={filterTag}
            onReload={fetchDocuments}
            reloading={loading}
          />
        ) : (
          <DocumentsToProcess
            documents={documents}
            selectedDocuments={selectedDocuments}
            onSelectDocument={handleSelectDocument}
          />
        )}
      </div>

      <div className="mb-6">
        <h2 id="adhoc-prompt-heading" className="text-xl font-semibold mb-2">Analysis Prompt</h2>
        {promptError && (
          <p role="alert" className="mb-2 text-sm text-red-600 dark:text-red-400">
            {promptError}{' '}
            <button type="button" onClick={fetchPromptTemplate} className="underline">
              Try again
            </button>
          </p>
        )}
        <textarea
          aria-labelledby="adhoc-prompt-heading"
          value={prompt}
          onChange={(e) => setPrompt(e.target.value)}
          className="w-full h-48 p-2 border rounded-sm bg-white dark:bg-gray-700 dark:border-gray-600"
        />
      </div>

      <div className="mb-6 flex justify-end items-center space-x-4">
        <button
          onClick={() => setPrompt(originalPrompt)}
          className="bg-gray-300 dark:bg-gray-600 px-4 py-2 rounded-sm hover:bg-gray-400 dark:hover:bg-gray-500"
        >
          Reset to Default
        </button>
        <button
          onClick={handleStartAnalysis}
          disabled={processing || selectedDocuments.length === 0 || prompt.trim() === ''}
          className="bg-blue-600 text-white px-4 py-2 rounded-sm hover:bg-blue-700 disabled:bg-gray-400"
        >
          {processing ? 'Analyzing...' : 'Start Analysis'}
        </button>
      </div>

      <div className="mb-6">
        <h2 className="text-xl font-semibold mb-2">Analysis Result</h2>
        <div aria-live="polite" className={`p-4 border rounded-sm ${!analysisResult && !error ? 'bg-gray-200 dark:bg-gray-800 text-gray-500' : 'bg-gray-50 dark:bg-gray-700 dark:border-gray-600'}`}>
          {error ? (
            <pre className="whitespace-pre-wrap text-red-500">{error}</pre>
          ) : analysisResult ? (
            <pre className="whitespace-pre-wrap">{analysisResult}</pre>
          ) : (
            <p>Start analysis to show results</p>
          )}
        </div>
      </div>
    </div>
  );
};

export default AdhocAnalysis;
