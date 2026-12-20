import React from "react";

interface ErrorBoundaryProps {
  /** Changing this value clears a shown error (the current route, say). */
  resetKey?: string;
  children: React.ReactNode;
}

interface ErrorBoundaryState {
  error: Error | null;
  resetKey?: string;
}

/**
 * Keeps an error thrown while rendering a page from blanking the whole app:
 * the sidebar stays usable and the page says what happened. Without it React
 * unmounts everything and leaves an empty window.
 */
class ErrorBoundary extends React.Component<ErrorBoundaryProps, ErrorBoundaryState> {
  state: ErrorBoundaryState = { error: null, resetKey: this.props.resetKey };

  static getDerivedStateFromError(error: unknown): Partial<ErrorBoundaryState> {
    return { error: error instanceof Error ? error : new Error(String(error)) };
  }

  static getDerivedStateFromProps(
    props: ErrorBoundaryProps,
    state: ErrorBoundaryState
  ): Partial<ErrorBoundaryState> | null {
    // Going to another page is a fresh start.
    if (props.resetKey !== state.resetKey) {
      return { error: null, resetKey: props.resetKey };
    }
    return null;
  }

  componentDidCatch(error: unknown, info: React.ErrorInfo) {
    console.error("A page failed to render:", error, info.componentStack);
  }

  render() {
    const { error } = this.state;
    if (!error) return this.props.children;

    return (
      <div role="alert" className="mx-auto max-w-2xl px-6 py-10">
        <h1 className="text-xl font-semibold">This page could not be shown</h1>
        <p className="mt-2 text-sm text-muted">
          Something went wrong while displaying it. Nothing was changed in
          paperless-ngx by this error. Reload the page; if it happens again,
          the details below help to find the cause.
        </p>
        <pre className="mt-4 overflow-x-auto whitespace-pre-wrap rounded-md border border-line bg-surface-2 p-3 font-mono text-xs">
          {error.message || String(error)}
        </pre>
        <button
          type="button"
          onClick={() => window.location.reload()}
          className="mt-4 inline-flex h-9 items-center rounded-md border border-line bg-surface px-4 text-sm font-medium hover:bg-surface-2"
        >
          Reload
        </button>
      </div>
    );
  }
}

export default ErrorBoundary;
